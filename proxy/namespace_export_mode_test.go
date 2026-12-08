package proxy

import (
	"context"
	"maps"
	"net"
	"testing"

	"github.com/stretchr/testify/require"
	namespacepb "go.temporal.io/api/namespace/v1"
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

func (s *adminserviceSuite) TestNamespaceReplicationExportMode() {
	const id = "11111111-1111-1111-1111-111111111111"
	const otherID = "22222222-2222-2222-2222-222222222222"
	active, empty := "ACTIVE_ONLY", ""
	local, remote := (config.NamespaceExportModeOverrides{
		id: {"local": &active, "remote": nil},
	}).ReceiverModes()

	for _, tt := range []struct {
		name      string
		modes     map[string]*string
		operation enumsspb.NamespaceOperation
		data      map[string]string
		want      map[string]string
	}{
		{name: "local create without metadata", modes: local, operation: enumsspb.NAMESPACE_OPERATION_CREATE,
			want: map[string]string{namespaceExportModeKey: active}},
		{name: "local update overrides conflicting value", modes: local, operation: enumsspb.NAMESPACE_OPERATION_UPDATE,
			data: map[string]string{namespaceExportModeKey: "DISABLED", "other": "setting"},
			want: map[string]string{namespaceExportModeKey: active, "other": "setting"}},
		{name: "remote preserves absence", modes: remote, operation: enumsspb.NAMESPACE_OPERATION_UPDATE,
			data: map[string]string{namespaceExportModeKey: active, "other": "setting"}, want: map[string]string{"other": "setting"}},
		{name: "remote preserves empty value", modes: map[string]*string{id: &empty}, operation: enumsspb.NAMESPACE_OPERATION_UPDATE,
			want: map[string]string{namespaceExportModeKey: ""}},
	} {
		s.Run(tt.name, func() {
			ctx := context.Background()
			task := exportModeTask(id, &namespacepb.NamespaceInfo{Id: id, Name: "translated", Data: maps.Clone(tt.data)})
			task.GetNamespaceTaskAttributes().NamespaceOperation = tt.operation
			other := exportModeTask(otherID, &namespacepb.NamespaceInfo{Id: otherID, Name: "translated", Data: map[string]string{namespaceExportModeKey: "other"}})
			resp := &adminservice.GetNamespaceReplicationMessagesResponse{
				Messages: &replicationpb.ReplicationMessages{ReplicationTasks: []*replicationpb.ReplicationTask{task, other, {}}, LastRetrievedMessageId: 42},
			}
			want := proto.CloneOf(resp)
			want.Messages.ReplicationTasks[0].GetNamespaceTaskAttributes().Info.Data = tt.want
			server := s.newAdminServiceProxyServer(adminProxyServerInput{overrides: AdminServiceOverrides{NamespaceExportModes: tt.modes}},
				NewReplicationStreamObserver(log.NewTestLogger()))
			req := &adminservice.GetNamespaceReplicationMessagesRequest{}
			s.adminClientMock.EXPECT().GetNamespaceReplicationMessages(ctx, req).Return(resp, nil)
			got, err := server.GetNamespaceReplicationMessages(ctx, req)
			s.Require().NoError(err)
			s.True(proto.Equal(want, got))
		})
	}

	s.Run("malformed matching task rejects the whole batch", func() {
		ctx := context.Background()
		resp := &adminservice.GetNamespaceReplicationMessagesResponse{
			Messages: &replicationpb.ReplicationMessages{
				ReplicationTasks: []*replicationpb.ReplicationTask{exportModeTask(id, &namespacepb.NamespaceInfo{Id: id}), exportModeTask(id, nil)},
			},
		}
		original := proto.CloneOf(resp)
		server := s.newAdminServiceProxyServer(adminProxyServerInput{overrides: AdminServiceOverrides{NamespaceExportModes: local}},
			NewReplicationStreamObserver(log.NewTestLogger()))
		req := &adminservice.GetNamespaceReplicationMessagesRequest{}
		s.adminClientMock.EXPECT().GetNamespaceReplicationMessages(ctx, req).Return(resp, nil)
		got, err := server.GetNamespaceReplicationMessages(ctx, req)
		s.Equal(codes.Unavailable, status.Code(err))
		s.Nil(got)
		s.True(proto.Equal(original, resp))
	})
}

func (s *adminserviceSuite) TestEagerNamespaceExportMode() {
	ctx := context.Background()
	id := "11111111-1111-1111-1111-111111111111"
	req := &adminservice.GetNamespaceRequest{Attributes: &adminservice.GetNamespaceRequest_Id{Id: id}}
	resp := &adminservice.GetNamespaceResponse{
		Info:          &namespacepb.NamespaceInfo{Id: id, Data: map[string]string{namespaceExportModeKey: "ACTIVE_ONLY", "other": "setting"}},
		ConfigVersion: 17,
	}
	want := proto.CloneOf(resp)
	delete(want.Info.Data, namespaceExportModeKey)
	server := s.newAdminServiceProxyServer(adminProxyServerInput{overrides: AdminServiceOverrides{NamespaceExportModes: map[string]*string{id: nil}}},
		NewReplicationStreamObserver(log.NewTestLogger()))
	s.adminClientMock.EXPECT().GetNamespace(ctx, req).Return(resp, nil)
	got, err := server.GetNamespace(ctx, req)
	s.Require().NoError(err)
	s.True(proto.Equal(want, got))
}

func exportModeTask(id string, info *namespacepb.NamespaceInfo) *replicationpb.ReplicationTask {
	return &replicationpb.ReplicationTask{
		TaskType: enumsspb.REPLICATION_TASK_TYPE_NAMESPACE_TASK,
		Attributes: &replicationpb.ReplicationTask_NamespaceTaskAttributes{
			NamespaceTaskAttributes: &replicationpb.NamespaceTaskAttributes{Id: id, Info: info, ConfigVersion: 17, FailoverVersion: 31},
		},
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
			local.NamespaceExportModeOverrides = config.NamespaceExportModeOverrides{
				exportModeTestID: {"local": &first.mode, "remote": &second.mode},
			}
			if tt.enablePeer {
				remote.NamespaceExportModeOverrides = config.NamespaceExportModeOverrides{
					exportModeTestID: {"local": &second.mode, "remote": &first.mode},
				}
			}
			for _, cfg := range []config.ClusterConnConfig{local, remote} {
				connection, err := NewClusterConnection(t.Context(), cfg, nil, loggers)
				require.NoError(t, err)
				connection.Start()
			}

			for _, dir := range []struct {
				name, addr, mode, readback string
			}{
				{name: "first receives", addr: addresses.localProxyOutbound, mode: first.mode, readback: `["ACTIVE_ONLY","DISABLED"]`},
				{name: "second receives", addr: addresses.remoteProxyOutbound, mode: second.mode, readback: `["DISABLED","ACTIVE_ONLY"]`},
			} {
				t.Run(dir.name, func(t *testing.T) {
					conn, err := grpc.NewClient(dir.addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
					require.NoError(t, err)
					t.Cleanup(func() { _ = conn.Close() })
					client := adminservice.NewAdminServiceClient(conn)
					req := &adminservice.GetNamespaceRequest{Attributes: &adminservice.GetNamespaceRequest_Id{Id: exportModeTestID}}
					var headers metadata.MD
					ctx := metadata.AppendToOutgoingContext(t.Context(), namespaceExportModeHeader, "1")
					resp, err := client.GetNamespace(ctx, req, grpc.Header(&headers))
					require.NoError(t, err)
					require.Equal(t, dir.mode, resp.GetInfo().GetData()[namespaceExportModeKey])
					if dir.addr == addresses.localProxyOutbound || tt.enablePeer {
						require.Equal(t, []string{dir.readback}, headers.Get(namespaceExportModeHeader))
					} else {
						require.Empty(t, headers.Get(namespaceExportModeHeader))
					}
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

func (c *exportModeTestCluster) start(t *testing.T, address string) {
	t.Helper()
	listener, err := net.Listen("tcp", address)
	require.NoError(t, err)
	server := grpc.NewServer()
	adminservice.RegisterAdminServiceServer(server, c)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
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
