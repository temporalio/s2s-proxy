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

func TestNamespaceExportModePolicy(t *testing.T) {
	const localName, remoteName = "orders.account", "orders"
	active, disabled, empty := "ACTIVE_ONLY", "DISABLED", ""
	translation := config.StringTranslator{Mappings: []config.StringMapping{{Local: localName, Remote: remoteName}}}
	localToRemote, err := translation.AsLocalToRemoteBiMap()
	require.NoError(t, err)
	cfg := config.ClusterConnConfig{
		DefaultNamespaceExportModes:  config.NamespaceExportModes{"local": &active, "remote": &disabled},
		NamespaceExportModeOverrides: config.NamespaceExportModeOverrides{localName: {"local": nil, "remote": &empty}},
	}
	local, remote := namespaceExportPolicies(cfg, localToRemote.Inverse())
	localWithSharedNames, _ := namespaceExportPolicies(cfg, nil)
	withoutPolicy, _ := namespaceExportPolicies(config.ClusterConnConfig{}, localToRemote.Inverse())
	for _, tt := range []struct {
		name, senderNamespace string
		policy                *namespaceExportPolicy
		want                  *namespaceExportModeRewrite
	}{
		{name: "unconfigured", senderNamespace: remoteName, policy: withoutPolicy},
		{name: "default to local receiver", senderNamespace: "other", policy: local, want: &namespaceExportModeRewrite{receiver: &active, sender: &disabled}},
		{name: "default to remote receiver", senderNamespace: "other", policy: remote, want: &namespaceExportModeRewrite{receiver: &disabled, sender: &active}},
		{name: "local receiver without translation", senderNamespace: localName, policy: localWithSharedNames, want: &namespaceExportModeRewrite{sender: &empty}},
		{name: "translated override removes local default", senderNamespace: remoteName, policy: local, want: &namespaceExportModeRewrite{sender: &empty}},
		{name: "local name override writes empty to remote", senderNamespace: localName, policy: remote, want: &namespaceExportModeRewrite{receiver: &empty}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, tt.policy.resolve(tt.senderNamespace))
		})
	}
}

func (s *adminserviceSuite) TestNamespaceReplicationExportMode() {
	const id = exportModeTestID
	const otherID = "22222222-2222-2222-2222-222222222222"
	const name = "orders.account"
	active, empty := "ACTIVE_ONLY", ""

	for _, tt := range []struct {
		name         string
		mode         *string
		operation    enumsspb.NamespaceOperation
		omitInfoUUID bool
		data         map[string]string
		want         map[string]string
	}{
		{name: "create fills absent mode", mode: &active, operation: enumsspb.NAMESPACE_OPERATION_CREATE,
			want: map[string]string{namespaceExportModeKey: active}},
		{name: "update overrides conflicting value", mode: &active, operation: enumsspb.NAMESPACE_OPERATION_UPDATE,
			data: map[string]string{namespaceExportModeKey: "DISABLED", "other": "setting"},
			want: map[string]string{namespaceExportModeKey: active, "other": "setting"}},
		{name: "update removes key", mode: nil, operation: enumsspb.NAMESPACE_OPERATION_UPDATE,
			data: map[string]string{namespaceExportModeKey: active, "other": "setting"}, want: map[string]string{"other": "setting"}},
		{name: "update writes empty value", mode: &empty, operation: enumsspb.NAMESPACE_OPERATION_UPDATE,
			want: map[string]string{namespaceExportModeKey: ""}},
		{name: "update retains task UUID when snapshot omits it", mode: &active, operation: enumsspb.NAMESPACE_OPERATION_UPDATE,
			omitInfoUUID: true, want: map[string]string{namespaceExportModeKey: active}},
	} {
		s.Run(tt.name, func() {
			ctx := context.Background()
			task := exportModeTask(id, &namespacepb.NamespaceInfo{Id: id, Name: name, Data: maps.Clone(tt.data)})
			task.GetNamespaceTaskAttributes().NamespaceOperation = tt.operation
			if tt.omitInfoUUID {
				task.GetNamespaceTaskAttributes().Info.Id = ""
			}
			other := exportModeTask(otherID, &namespacepb.NamespaceInfo{Id: otherID, Name: "another.account", Data: map[string]string{namespaceExportModeKey: "other"}})
			recreated := exportModeTask(otherID, &namespacepb.NamespaceInfo{Id: otherID, Name: name, Data: maps.Clone(tt.data)})
			resp := &adminservice.GetNamespaceReplicationMessagesResponse{
				Messages: &replicationpb.ReplicationMessages{
					ReplicationTasks: []*replicationpb.ReplicationTask{task, other, recreated, {}}, LastRetrievedMessageId: 42,
				},
			}
			want := proto.CloneOf(resp)
			want.Messages.ReplicationTasks[0].GetNamespaceTaskAttributes().Info.Data = tt.want
			want.Messages.ReplicationTasks[2].GetNamespaceTaskAttributes().Info.Data = tt.want
			server := s.newAdminServiceProxyServer(adminProxyServerInput{overrides: AdminServiceOverrides{namespaceExportPolicy: testExportPolicy(name, tt.mode)}},
				NewReplicationStreamObserver(log.NewTestLogger()))
			req := &adminservice.GetNamespaceReplicationMessagesRequest{}
			s.adminClientMock.EXPECT().GetNamespaceReplicationMessages(ctx, req).Return(resp, nil)
			got, err := server.GetNamespaceReplicationMessages(ctx, req)
			s.Require().NoError(err)
			s.True(proto.Equal(want, got))
		})
	}

	for _, tt := range []struct {
		name, wantError string
		info            *namespacepb.NamespaceInfo
	}{
		{name: "conflicting snapshot UUID", info: &namespacepb.NamespaceInfo{Id: otherID, Name: name},
			wantError: `expected namespace UUID "` + id + `", got "` + otherID + `"`},
		{name: "missing snapshot name", info: &namespacepb.NamespaceInfo{Id: id}, wantError: "namespace name is missing"},
	} {
		s.Run(tt.name+" rejects the whole batch", func() {
			ctx := context.Background()
			resp := &adminservice.GetNamespaceReplicationMessagesResponse{
				Messages: &replicationpb.ReplicationMessages{
					ReplicationTasks: []*replicationpb.ReplicationTask{
						exportModeTask(id, &namespacepb.NamespaceInfo{Id: id, Name: name}),
						exportModeTask(id, tt.info),
					},
				},
			}
			original := proto.CloneOf(resp)
			_, policy := namespaceExportPolicies(config.ClusterConnConfig{
				DefaultNamespaceExportModes: config.NamespaceExportModes{"local": nil, "remote": &active},
			}, nil)
			server := s.newAdminServiceProxyServer(adminProxyServerInput{overrides: AdminServiceOverrides{namespaceExportPolicy: policy}},
				NewReplicationStreamObserver(log.NewTestLogger()))
			req := &adminservice.GetNamespaceReplicationMessagesRequest{}
			s.adminClientMock.EXPECT().GetNamespaceReplicationMessages(ctx, req).Return(resp, nil)
			got, err := server.GetNamespaceReplicationMessages(ctx, req)
			s.Equal(codes.Unavailable, status.Code(err))
			s.ErrorContains(err, tt.wantError)
			s.Nil(got)
			s.True(proto.Equal(original, resp))
		})
	}
}

func (s *adminserviceSuite) TestEagerNamespaceExportMode() {
	ctx := context.Background()
	id := "11111111-1111-1111-1111-111111111111"
	name := "orders.account"
	for _, tt := range []struct {
		name   string
		req    *adminservice.GetNamespaceRequest
		policy *namespaceExportPolicy
	}{
		{name: "by UUID", req: &adminservice.GetNamespaceRequest{Attributes: &adminservice.GetNamespaceRequest_Id{Id: id}},
			policy: testExportPolicy(name, nil)},
		{name: "by name", req: &adminservice.GetNamespaceRequest{Attributes: &adminservice.GetNamespaceRequest_Namespace{Namespace: name}},
			policy: testExportPolicy(name, nil)},
		{name: "unconfigured", req: &adminservice.GetNamespaceRequest{Attributes: &adminservice.GetNamespaceRequest_Id{Id: id}}},
	} {
		s.Run(tt.name, func() {
			resp := &adminservice.GetNamespaceResponse{
				Info:          &namespacepb.NamespaceInfo{Id: id, Name: name, Data: map[string]string{namespaceExportModeKey: "ACTIVE_ONLY", "other": "setting"}},
				ConfigVersion: 17,
			}
			want := proto.CloneOf(resp)
			if tt.policy != nil {
				delete(want.Info.Data, namespaceExportModeKey)
			}
			server := s.newAdminServiceProxyServer(adminProxyServerInput{overrides: AdminServiceOverrides{namespaceExportPolicy: tt.policy}},
				NewReplicationStreamObserver(log.NewTestLogger()))
			s.adminClientMock.EXPECT().GetNamespace(ctx, tt.req).Return(resp, nil)
			got, err := server.GetNamespace(ctx, tt.req)
			s.Require().NoError(err)
			s.True(proto.Equal(want, got))
		})
	}
}

func testExportPolicy(name string, mode *string) *namespaceExportPolicy {
	return &namespaceExportPolicy{
		byLocalName: config.NamespaceExportModeOverrides{name: {"remote": mode}},
	}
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
		name        string
		mux         bool
		enablePeer  bool
		sameName    bool
		defaultOnly bool
	}{
		{name: "TCP with a shared name", sameName: true},
		{name: "TCP with one proxy enabled"},
		{name: "TCP with both proxies enabled", enablePeer: true},
		{name: "TCP with a connection default", defaultOnly: true},
		{name: "mux with one proxy enabled", mux: true},
		{name: "mux with both proxies enabled", mux: true, enablePeer: true},
		{name: "mux with a connection default on both proxies", mux: true, enablePeer: true, defaultOnly: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			addresses := getDynamicPlccAddresses(t)
			first := exportModeTestCluster{namespace: "orders.account", mode: "ACTIVE_ONLY"}
			second := exportModeTestCluster{namespace: "orders", mode: "DISABLED"}
			if tt.sameName {
				second.namespace = first.namespace
			}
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
			if !tt.sameName {
				local.NamespaceTranslation.Mappings = []config.StringMapping{{Local: first.namespace, Remote: second.namespace}}
				if tt.enablePeer {
					remote.NamespaceTranslation.Mappings = []config.StringMapping{{Local: second.namespace, Remote: first.namespace}}
				}
			}
			if tt.defaultOnly {
				local.DefaultNamespaceExportModes = config.NamespaceExportModes{"local": &first.mode, "remote": &second.mode}
				if tt.enablePeer {
					remote.DefaultNamespaceExportModes = config.NamespaceExportModes{"local": &second.mode, "remote": &first.mode}
				}
			} else {
				local.DefaultNamespaceExportModes = config.NamespaceExportModes{"local": nil, "remote": nil}
				local.NamespaceExportModeOverrides = config.NamespaceExportModeOverrides{
					first.namespace: {"local": &first.mode, "remote": &second.mode},
				}
				if tt.enablePeer {
					remote.NamespaceExportModeOverrides = config.NamespaceExportModeOverrides{
						second.namespace: {"local": &second.mode, "remote": &first.mode},
					}
				}
			}
			for _, cfg := range []config.ClusterConnConfig{local, remote} {
				connection, err := NewClusterConnection(t.Context(), cfg, nil, loggers)
				require.NoError(t, err)
				connection.Start()
			}

			for _, dir := range []struct {
				name, addr, namespace, mode, readback string
			}{
				{name: "first receives", addr: addresses.localProxyOutbound, namespace: first.namespace,
					mode: first.mode, readback: `["ACTIVE_ONLY","DISABLED"]`},
				{name: "second receives", addr: addresses.remoteProxyOutbound, namespace: second.namespace,
					mode: second.mode, readback: `["DISABLED","ACTIVE_ONLY"]`},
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
					require.Equal(t, dir.namespace, resp.GetInfo().GetName())
					require.Equal(t, dir.mode, resp.GetInfo().GetData()[namespaceExportModeKey])
					if dir.addr == addresses.localProxyOutbound || tt.enablePeer {
						require.Equal(t, []string{dir.readback}, headers.Get(namespaceExportModeHeader))
					} else {
						require.Empty(t, headers.Get(namespaceExportModeHeader))
					}
					var unrequestedHeaders metadata.MD
					_, err = client.GetNamespace(t.Context(), req, grpc.Header(&unrequestedHeaders))
					require.NoError(t, err)
					require.Empty(t, unrequestedHeaders.Get(namespaceExportModeHeader))
					batch, err := client.GetNamespaceReplicationMessages(t.Context(), &adminservice.GetNamespaceReplicationMessagesRequest{})
					require.NoError(t, err)
					require.Len(t, batch.GetMessages().GetReplicationTasks(), 1)
					info := batch.Messages.ReplicationTasks[0].GetNamespaceTaskAttributes().GetInfo()
					require.Equal(t, dir.namespace, info.GetName())
					require.Equal(t, dir.mode, info.GetData()[namespaceExportModeKey])
				})
			}
		})
	}
}

type exportModeTestCluster struct {
	adminservice.UnimplementedAdminServiceServer
	namespace string
	mode      string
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
	return &namespacepb.NamespaceInfo{Id: exportModeTestID, Name: c.namespace, Data: map[string]string{namespaceExportModeKey: c.mode}}
}
