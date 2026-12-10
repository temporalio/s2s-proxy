package proxy

import (
	"context"
	"fmt"
	"net"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	namespacepb "go.temporal.io/api/namespace/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/server/api/adminservice/v1"
	"go.temporal.io/server/common/log"
	"go.temporal.io/server/common/primitives"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"gopkg.in/yaml.v3"

	"github.com/temporalio/s2s-proxy/config"
	"github.com/temporalio/s2s-proxy/logging"
)

func TestNamespaceFieldPreservationThroughProxyConnections(t *testing.T) {
	const localPolicy = "preserveNamespaceFields: {local: [info.description, info.data.team.color], remote: [info.data.team.color]}"
	const remotePolicy = "preserveNamespaceFields: {local: [info.data.team.color], remote: [info.description, info.data.team.color]}"
	for _, tt := range []struct {
		name                                                  string
		mux, both, missing, deny, localCredentials, localOnly bool
	}{
		{name: "TCP one configured proxy with local credentials", localCredentials: true},
		{name: "TCP both proxies configured", both: true},
		{name: "mux one configured proxy", mux: true},
		{name: "mux both proxies configured with a 100-namespace page", mux: true, both: true},
		{name: "local list leaves the remote direction unchanged", localOnly: true},
		{name: "typed absence via stock peer", missing: true},
		{name: "name-scoped stock peer rejects reverse read", deny: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			addresses := getDynamicPlccAddresses(t)
			pageSize := 2
			wantBatchReads := 1
			if tt.mux && tt.both {
				pageSize, wantBatchReads = 100, 100
			}
			first := fieldPreservationFrontend{name: "orders.account", description: "west", color: "blue", pageSize: pageSize}
			second := fieldPreservationFrontend{name: "orders", description: "east", color: "red", pageSize: pageSize, missing: tt.missing}
			first.start(t, addresses.localTemporalAddr)
			second.start(t, addresses.remoteTemporalAddr)

			local := makeTCPClusterConfig("first", 0, 0, "", addresses.localTemporalAddr,
				addresses.localProxyInbound, addresses.localProxyOutbound, addresses.remoteProxyInbound)
			remote := makeTCPClusterConfig("second", 0, 0, "", addresses.remoteTemporalAddr,
				addresses.remoteProxyInbound, addresses.remoteProxyOutbound, addresses.localProxyInbound)
			if tt.mux {
				local = makeMuxClusterConfig("first", config.ConnTypeMuxServer, 0, 0, "",
					addresses.localTemporalAddr, addresses.localProxyOutbound, addresses.localProxyInbound)
				remote = makeMuxClusterConfig("second", config.ConnTypeMuxClient, 0, 0, "",
					addresses.remoteTemporalAddr, addresses.remoteProxyOutbound, addresses.localProxyInbound)
			}
			local.NamespaceTranslation.Mappings = []config.StringMapping{{Local: first.name, Remote: second.name}}
			policy := localPolicy
			if tt.localOnly {
				policy = "preserveNamespaceFields: {local: [info.description, info.data.team.color]}"
			}
			require.NoError(t, yaml.Unmarshal([]byte(policy), &local))
			if tt.both {
				remote.NamespaceTranslation.Mappings = []config.StringMapping{{Local: second.name, Remote: first.name}}
				require.NoError(t, yaml.Unmarshal([]byte(remotePolicy), &remote))
			}
			if tt.deny {
				remote.ACLPolicy = &config.ACLPolicy{AllowedNamespaces: []string{second.name}}
			}
			if tt.localCredentials {
				first.authorization = []string{testBearerToken}
				local.Local.Credentials = &config.CredentialsConfig{Identity: config.CredentialIdentityProxy}
			}

			loggers := logging.NewLoggerProvider(log.NewTestLogger(), config.NewMockConfigProvider(config.S2SProxyConfig{}))
			var connections []*ClusterConnection
			for _, cfg := range []config.ClusterConnConfig{local, remote} {
				conn, err := newClusterConnection(t.Context(), cfg, nil, loggers, staticCredentialProvider{creds: staticCredentials{}})
				require.NoError(t, err)
				conn.Start()
				connections = append(connections, conn)
			}
			for _, conn := range connections {
				require.Eventually(t, conn.AcceptingOutboundTraffic, 5*time.Second, 10*time.Millisecond)
			}

			for _, side := range []struct {
				address string

				receiver, sender *fieldPreservationFrontend
			}{
				{addresses.localProxyOutbound, &first, &second},
				{addresses.remoteProxyOutbound, &second, &first},
			} {
				if side.sender.missing {
					continue
				}
				t.Run(side.receiver.name, func(t *testing.T) {
					conn, err := grpc.NewClient(side.address, grpc.WithTransportCredentials(insecure.NewCredentials()))
					require.NoError(t, err)
					t.Cleanup(func() { _ = conn.Close() })
					client := adminservice.NewAdminServiceClient(conn)
					ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
					defer cancel()
					ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer fixture")
					started := time.Now()
					batch, err := client.GetNamespaceReplicationMessages(ctx, &adminservice.GetNamespaceReplicationMessagesRequest{})
					if tt.deny && side.receiver == &second {
						require.Equal(t, codes.PermissionDenied, status.Code(err), "%v", err)
						require.Nil(t, batch)
						require.Zero(t, second.reads.Load())
						return
					}
					require.NoError(t, err)
					require.EqualValues(t, 42, batch.GetMessages().GetLastRetrievedMessageId())
					require.Len(t, batch.GetMessages().GetReplicationTasks(), pageSize)
					t.Logf("fetched %d namespace snapshots in %s", pageSize, time.Since(started))

					resp, err := client.GetNamespace(ctx, &adminservice.GetNamespaceRequest{
						Attributes: &adminservice.GetNamespaceRequest_Id{Id: fieldPreservationRPCID},
					})
					require.NoError(t, err)

					views := []*namespacepb.NamespaceInfo{resp.GetInfo()}
					for _, task := range batch.GetMessages().GetReplicationTasks() {
						views = append(views, task.GetNamespaceTaskAttributes().GetInfo())
					}
					for _, info := range views {
						require.Equal(t, side.receiver.name, info.GetName())
						require.Equal(t, side.sender.description, info.GetData()["shared"])
						description := side.sender.description
						if side.receiver == &first {
							description = side.receiver.description
						}
						require.Equal(t, description, info.GetDescription())
						switch {
						case side.receiver.missing:
							require.NotContains(t, info.GetData(), "team.color")
						case tt.localOnly && side.receiver == &second:
							require.Equal(t, side.sender.color, info.GetData()["team.color"])
						default:
							require.Equal(t, side.receiver.color, info.GetData()["team.color"])
						}

					}
					wantReads := int32(wantBatchReads + 1)
					if tt.both {
						wantReads *= 2
					}
					if tt.localOnly && side.receiver == &second {
						wantReads = 0
					}
					require.Equal(t, wantReads, side.receiver.reads.Load())
				})
			}
		})
	}
}

type fieldPreservationFrontend struct {
	adminservice.UnimplementedAdminServiceServer
	name, description, color string
	authorization            []string
	pageSize                 int
	missing                  bool
	reads                    atomic.Int32
}

type fieldPreservationWorkflowService struct {
	workflowservice.UnimplementedWorkflowServiceServer
	frontend *fieldPreservationFrontend
}

func (f *fieldPreservationFrontend) start(t *testing.T, addr string) {
	t.Helper()
	listener, err := net.Listen("tcp", addr)
	require.NoError(t, err)
	server := grpc.NewServer()
	adminservice.RegisterAdminServiceServer(server, f)
	workflowservice.RegisterWorkflowServiceServer(server, fieldPreservationWorkflowService{frontend: f})
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
}

func (f *fieldPreservationFrontend) info() *namespacepb.NamespaceInfo {
	return &namespacepb.NamespaceInfo{
		Id: fieldPreservationRPCID, Name: f.name, Description: f.description,
		Data: map[string]string{"team.color": f.color, "shared": f.description},
	}
}

func (s fieldPreservationWorkflowService) DescribeNamespace(ctx context.Context, req *workflowservice.DescribeNamespaceRequest) (*workflowservice.DescribeNamespaceResponse, error) {
	f := s.frontend
	f.reads.Add(1)
	redirection := metadata.ValueFromIncomingContext(ctx, DCRedirectionContextHeaderName)
	id, err := primitives.ParseUUID(req.GetId())
	if err != nil || id == nil || req.GetNamespace() != "" || req.GetWeakConsistency() ||
		len(redirection) != 1 || redirection[0] != "false" || !slices.Equal(f.authorization, metadata.ValueFromIncomingContext(ctx, "authorization")) {
		return nil, status.Error(codes.InvalidArgument, "unexpected preservation lookup request or metadata")
	}
	if f.missing {
		return nil, serviceerror.ToStatus(serviceerror.NewNamespaceNotFound(req.GetId())).Err()
	}
	info := f.info()
	info.Id = req.GetId()
	return &workflowservice.DescribeNamespaceResponse{NamespaceInfo: info, IsGlobalNamespace: true}, nil
}

func (f *fieldPreservationFrontend) GetNamespace(context.Context, *adminservice.GetNamespaceRequest) (*adminservice.GetNamespaceResponse, error) {
	return &adminservice.GetNamespaceResponse{
		Info: f.info(), IsGlobalNamespace: true, Config: &namespacepb.NamespaceConfig{},
		ReplicationConfig: replicationConfig("first", "first", "second"),
	}, nil
}

func (f *fieldPreservationFrontend) GetNamespaceReplicationMessages(context.Context, *adminservice.GetNamespaceReplicationMessagesRequest) (*adminservice.GetNamespaceReplicationMessagesResponse, error) {
	response := namespaceMessages()
	response.Messages.LastRetrievedMessageId = 42
	for i := range f.pageSize {
		info := f.info()
		info.Id = ""
		id := fieldPreservationRPCID
		if f.pageSize > 2 {
			id = fmt.Sprintf("00000000-0000-0000-0000-%012d", i)
		}
		task := fieldPreservationTask(id, info)
		attrs := task.GetNamespaceTaskAttributes()
		attrs.ReplicationConfig = replicationConfig("first", "first", "second")
		response.Messages.ReplicationTasks = append(response.Messages.ReplicationTasks, task)
	}
	return response, nil
}
