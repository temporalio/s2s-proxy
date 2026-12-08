package proxy

import (
	"context"
	"maps"

	namespacepb "go.temporal.io/api/namespace/v1"
	"go.temporal.io/server/api/adminservice/v1"
	enumsspb "go.temporal.io/server/api/enums/v1"
	replicationpb "go.temporal.io/server/api/replication/v1"
	"go.temporal.io/server/common/log"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/temporalio/s2s-proxy/config"
)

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

func (s *adminserviceSuite) TestOneOrTwoProxiesPreserveExportMode() {
	const id = "11111111-1111-1111-1111-111111111111"
	mode := "ACTIVE_ONLY"
	cloudLocal, cloudRemote := (config.NamespaceExportModeOverrides{id: {"local": &mode, "remote": nil}}).ReceiverModes()
	peerLocal, peerRemote := (config.NamespaceExportModeOverrides{id: {"local": nil, "remote": &mode}}).ReceiverModes()
	for _, tt := range []struct {
		name  string
		cloud map[string]*string
		first map[string]*string
		next  map[string]*string
	}{
		{name: "to Cloud", cloud: cloudLocal, first: peerRemote, next: cloudLocal},
		{name: "to self-hosted", cloud: cloudRemote, first: cloudRemote, next: peerLocal},
	} {
		s.Run(tt.name, func() {
			ctx := context.Background()
			req := &adminservice.GetNamespaceReplicationMessagesRequest{}
			task := exportModeTask(id, &namespacepb.NamespaceInfo{Id: id, Data: map[string]string{namespaceExportModeKey: "DISABLED"}})
			original := &adminservice.GetNamespaceReplicationMessagesResponse{
				Messages: &replicationpb.ReplicationMessages{ReplicationTasks: []*replicationpb.ReplicationTask{task}},
			}
			call := func(in *adminservice.GetNamespaceReplicationMessagesResponse, modes map[string]*string) *adminservice.GetNamespaceReplicationMessagesResponse {
				server := s.newAdminServiceProxyServer(adminProxyServerInput{overrides: AdminServiceOverrides{NamespaceExportModes: modes}},
					NewReplicationStreamObserver(log.NewTestLogger()))
				s.adminClientMock.EXPECT().GetNamespaceReplicationMessages(ctx, req).Return(in, nil)
				out, err := server.GetNamespaceReplicationMessages(ctx, req)
				s.Require().NoError(err)
				return out
			}
			one := call(proto.CloneOf(original), tt.cloud)
			two := call(call(proto.CloneOf(original), tt.first), tt.next)
			s.True(proto.Equal(one, two))
		})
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
