package proxy

import (
	"context"
	"maps"
	"net"
	"testing"

	"github.com/stretchr/testify/require"
	namespacepb "go.temporal.io/api/namespace/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/server/api/adminservice/v1"
	enumsspb "go.temporal.io/server/api/enums/v1"
	replicationpb "go.temporal.io/server/api/replication/v1"
	"go.temporal.io/server/common/log"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/temporalio/s2s-proxy/config"
	"github.com/temporalio/s2s-proxy/logging"
)

const exportModeTestID = "11111111-1111-1111-1111-111111111111"

type describeNamespaceFunc func(context.Context, *workflowservice.DescribeNamespaceRequest) (*workflowservice.DescribeNamespaceResponse, error)

func (f describeNamespaceFunc) DescribeNamespace(ctx context.Context, req *workflowservice.DescribeNamespaceRequest, _ ...grpc.CallOption) (*workflowservice.DescribeNamespaceResponse, error) {
	return f(ctx, req)
}

func (s *adminserviceSuite) TestNamespaceReplicationExportMode() {
	for _, tt := range []struct {
		name      string
		incoming  map[string]string
		receiver  map[string]string
		readError error
		want      map[string]string
	}{
		{name: "keep enabled when sender omits key", receiver: map[string]string{namespaceExportModeKey: "ACTIVE_ONLY"},
			want: map[string]string{namespaceExportModeKey: "ACTIVE_ONLY"}},
		{name: "keep disabled when sender enables export", incoming: map[string]string{namespaceExportModeKey: "ACTIVE_ONLY", "other": "sender"},
			receiver: map[string]string{namespaceExportModeKey: "DISABLED", "other": "receiver"},
			want:     map[string]string{namespaceExportModeKey: "DISABLED", "other": "sender"}},
		{name: "preserve an absent key", incoming: map[string]string{namespaceExportModeKey: "ACTIVE_ONLY", "other": "sender"},
			want: map[string]string{"other": "sender"}},
		{name: "preserve an explicitly empty value", receiver: map[string]string{namespaceExportModeKey: ""},
			want: map[string]string{namespaceExportModeKey: ""}},
		{name: "bootstrap without inheriting export", incoming: map[string]string{namespaceExportModeKey: "ACTIVE_ONLY"},
			readError: status.Error(codes.NotFound, "namespace absent"), want: map[string]string{}},
	} {
		s.Run(tt.name, func() {
			ctx := context.Background()
			req := &adminservice.GetNamespaceReplicationMessagesRequest{}
			makeTask := func() *replicationpb.NamespaceTaskAttributes {
				task := namespaceTask("same-name", namespaceReplicationConfig("self-hosted"), 8, nil)
				task.Id = exportModeTestID
				task.Info.Data = maps.Clone(tt.incoming)
				task.ConfigVersion = 42
				return task
			}
			create, update, unrelated := makeTask(), makeTask(), makeTask()
			create.NamespaceOperation = enumsspb.NAMESPACE_OPERATION_CREATE
			update.NamespaceOperation = enumsspb.NAMESPACE_OPERATION_UPDATE
			unrelated.Id = "22222222-2222-2222-2222-222222222222"
			unrelated.ReplicationConfig = replicationConfig("self-hosted", "self-hosted", "another-cluster")
			resp := namespaceMessages(create, update, unrelated)
			resp.Messages.LastRetrievedMessageId = 17
			want := proto.CloneOf(resp)
			for _, task := range want.GetMessages().GetReplicationTasks()[:2] {
				task.GetNamespaceTaskAttributes().Info.Data = tt.want
			}

			reads := 0
			receiver := describeNamespaceFunc(func(ctx context.Context, req *workflowservice.DescribeNamespaceRequest) (*workflowservice.DescribeNamespaceResponse, error) {
				reads++
				s.Equal(exportModeTestID, req.GetId())
				s.Empty(req.GetNamespace())
				outgoing, _ := metadata.FromOutgoingContext(ctx)
				s.Equal([]string{"false"}, outgoing.Get(DCRedirectionContextHeaderName))
				_, hasDeadline := ctx.Deadline()
				s.True(hasDeadline)
				return &workflowservice.DescribeNamespaceResponse{
					NamespaceInfo: &namespacepb.NamespaceInfo{Id: exportModeTestID, Name: "receiver-name", Data: tt.receiver},
				}, tt.readError
			})
			server := s.newAdminServiceProxyServer(adminProxyServerInput{overrides: AdminServiceOverrides{exportModeReceiver: receiver}}, &ReplicationStreamObserver{})
			s.adminClientMock.EXPECT().GetNamespaceReplicationMessages(ctx, req).Return(resp, nil)
			s.expectDescribeClusters()
			got, err := server.GetNamespaceReplicationMessages(ctx, req)
			s.Require().NoError(err)
			s.True(proto.Equal(want, got), "want %v, got %v", want, got)
			s.Equal(1, reads)
		})
	}
}

func (s *adminserviceSuite) TestNamespaceExportModeRejectsBatchOnReadFailure() {
	ctx := context.Background()
	req := &adminservice.GetNamespaceReplicationMessagesRequest{}
	first := namespaceTask("first", namespaceReplicationConfig("self-hosted"), 8, nil)
	first.Id = exportModeTestID
	second := namespaceTask("second", namespaceReplicationConfig("self-hosted"), 8, nil)
	second.Id = "22222222-2222-2222-2222-222222222222"
	resp := namespaceMessages(first, second)
	original := proto.CloneOf(resp)
	receiver := describeNamespaceFunc(func(_ context.Context, req *workflowservice.DescribeNamespaceRequest) (*workflowservice.DescribeNamespaceResponse, error) {
		if req.GetId() == second.Id {
			return nil, status.Error(codes.PermissionDenied, "lookup denied")
		}
		return &workflowservice.DescribeNamespaceResponse{
			NamespaceInfo: &namespacepb.NamespaceInfo{Id: first.Id, Data: map[string]string{namespaceExportModeKey: "ACTIVE_ONLY"}},
		}, nil
	})
	server := s.newAdminServiceProxyServer(adminProxyServerInput{overrides: AdminServiceOverrides{exportModeReceiver: receiver}}, &ReplicationStreamObserver{})
	s.adminClientMock.EXPECT().GetNamespaceReplicationMessages(ctx, req).Return(resp, nil)
	s.expectDescribeClusters()
	got, err := server.GetNamespaceReplicationMessages(ctx, req)
	s.Equal(codes.Unavailable, status.Code(err))
	s.ErrorContains(err, "lookup denied")
	s.Nil(got)
	s.True(proto.Equal(original, resp))
}

func (s *adminserviceSuite) TestEagerNamespaceExportModeReadsCurrentReceiver() {
	ctx := context.Background()
	req := &adminservice.GetNamespaceRequest{Attributes: &adminservice.GetNamespaceRequest_Id{Id: exportModeTestID}}
	resp := &adminservice.GetNamespaceResponse{
		Info:              &namespacepb.NamespaceInfo{Id: exportModeTestID, Data: map[string]string{"other": "unchanged"}},
		ReplicationConfig: namespaceReplicationConfig("cloud"),
		ConfigVersion:     17,
	}
	var value string
	receiver := describeNamespaceFunc(func(context.Context, *workflowservice.DescribeNamespaceRequest) (*workflowservice.DescribeNamespaceResponse, error) {
		return &workflowservice.DescribeNamespaceResponse{
			NamespaceInfo: &namespacepb.NamespaceInfo{Id: exportModeTestID, Data: map[string]string{namespaceExportModeKey: value}},
		}, nil
	})
	server := s.newAdminServiceProxyServer(adminProxyServerInput{overrides: AdminServiceOverrides{exportModeReceiver: receiver}}, &ReplicationStreamObserver{})
	s.expectDescribeClusters()
	for _, value = range []string{"DISABLED", "ACTIVE_ONLY"} {
		s.adminClientMock.EXPECT().GetNamespace(ctx, req).Return(proto.CloneOf(resp), nil)
		got, err := server.GetNamespace(ctx, req)
		s.Require().NoError(err)
		want := proto.CloneOf(resp)
		want.Info.Data[namespaceExportModeKey] = value
		s.True(proto.Equal(want, got))
	}
}

func TestNamespaceExportModeThroughProxyConnections(t *testing.T) {
	for _, tt := range []struct {
		name       string
		mux        bool
		enablePeer bool
	}{
		{name: "TCP with one proxy enabled"},
		{name: "TCP with both proxies enabled", enablePeer: true},
		{name: "mux with one proxy enabled", mux: true},
		{name: "mux with both proxies enabled", mux: true, enablePeer: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			addresses := getDynamicPlccAddresses(t)
			first := exportModeTestCluster{cluster: "first", mode: "ACTIVE_ONLY"}
			second := exportModeTestCluster{cluster: "second", mode: "DISABLED"}
			first.start(t, addresses.localTemporalAddr)
			second.start(t, addresses.remoteTemporalAddr)

			loggers := logging.NewLoggerProvider(log.NewTestLogger(), config.NewMockConfigProvider(config.S2SProxyConfig{}))
			local := makeTCPClusterConfig("first", 0, 0, "",
				addresses.localTemporalAddr, addresses.localProxyInbound, addresses.localProxyOutbound, addresses.remoteProxyInbound)
			remote := makeTCPClusterConfig("second", 0, 0, "",
				addresses.remoteTemporalAddr, addresses.remoteProxyInbound, addresses.remoteProxyOutbound, addresses.localProxyInbound)
			if tt.mux {
				local = makeMuxClusterConfig("first", config.ConnTypeMuxServer, 0, 0, "",
					addresses.localTemporalAddr, addresses.localProxyOutbound, addresses.localProxyInbound)
				remote = makeMuxClusterConfig("second", config.ConnTypeMuxClient, 0, 0, "",
					addresses.remoteTemporalAddr, addresses.remoteProxyOutbound, addresses.localProxyInbound)
			}
			local.PreserveNamespaceExportMode = true
			remote.PreserveNamespaceExportMode = tt.enablePeer
			for _, cfg := range []config.ClusterConnConfig{local, remote} {
				connection, err := NewClusterConnection(t.Context(), cfg, nil, loggers)
				require.NoError(t, err)
				connection.Start()
			}

			for _, dir := range []struct {
				name, addr, mode string
			}{
				{name: "first receives", addr: addresses.localProxyOutbound, mode: first.mode},
				{name: "second receives", addr: addresses.remoteProxyOutbound, mode: second.mode},
			} {
				t.Run(dir.name, func(t *testing.T) {
					conn, err := grpc.NewClient(dir.addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
					require.NoError(t, err)
					t.Cleanup(func() { _ = conn.Close() })
					client := adminservice.NewAdminServiceClient(conn)
					resp, err := client.GetNamespace(t.Context(), &adminservice.GetNamespaceRequest{Attributes: &adminservice.GetNamespaceRequest_Id{Id: exportModeTestID}})
					require.NoError(t, err)
					require.Equal(t, dir.mode, resp.GetInfo().GetData()[namespaceExportModeKey])
					batch, err := client.GetNamespaceReplicationMessages(t.Context(), &adminservice.GetNamespaceReplicationMessagesRequest{})
					require.NoError(t, err)
					require.Len(t, batch.GetMessages().GetReplicationTasks(), 1)
					require.Equal(t, dir.mode, batch.Messages.ReplicationTasks[0].GetNamespaceTaskAttributes().GetInfo().GetData()[namespaceExportModeKey])
				})
			}
		})
	}
}

type exportModeTestCluster struct {
	adminservice.UnimplementedAdminServiceServer
	cluster string
	mode    string
}

type exportModeTestWorkflowService struct {
	workflowservice.UnimplementedWorkflowServiceServer
	cluster *exportModeTestCluster
}

func (c *exportModeTestCluster) start(t *testing.T, address string) {
	t.Helper()
	listener, err := net.Listen("tcp", address)
	require.NoError(t, err)
	server := grpc.NewServer()
	adminservice.RegisterAdminServiceServer(server, c)
	workflowservice.RegisterWorkflowServiceServer(server, &exportModeTestWorkflowService{cluster: c})
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
}

func (c *exportModeTestCluster) DescribeCluster(context.Context, *adminservice.DescribeClusterRequest) (*adminservice.DescribeClusterResponse, error) {
	return &adminservice.DescribeClusterResponse{ClusterName: c.cluster}, nil
}

func (w *exportModeTestWorkflowService) DescribeNamespace(_ context.Context, req *workflowservice.DescribeNamespaceRequest) (*workflowservice.DescribeNamespaceResponse, error) {
	if req.GetId() != exportModeTestID {
		return nil, status.Error(codes.NotFound, "namespace absent")
	}
	return &workflowservice.DescribeNamespaceResponse{NamespaceInfo: w.cluster.info()}, nil
}

func (c *exportModeTestCluster) GetNamespace(context.Context, *adminservice.GetNamespaceRequest) (*adminservice.GetNamespaceResponse, error) {
	return &adminservice.GetNamespaceResponse{Info: c.info(), ReplicationConfig: replicationConfig("first", "first", "second")}, nil
}

func (c *exportModeTestCluster) GetNamespaceReplicationMessages(context.Context, *adminservice.GetNamespaceReplicationMessagesRequest) (*adminservice.GetNamespaceReplicationMessagesResponse, error) {
	return namespaceMessages(&replicationpb.NamespaceTaskAttributes{
		Id: exportModeTestID, Info: c.info(), ReplicationConfig: replicationConfig("first", "first", "second"),
	}), nil
}

func (c *exportModeTestCluster) info() *namespacepb.NamespaceInfo {
	return &namespacepb.NamespaceInfo{Id: exportModeTestID, Name: c.cluster + "-namespace", Data: map[string]string{namespaceExportModeKey: c.mode}}
}
