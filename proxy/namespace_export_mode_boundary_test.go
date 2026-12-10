package proxy

import (
	"context"

	enumspb "go.temporal.io/api/enums/v1"
	namespacepb "go.temporal.io/api/namespace/v1"
	"go.temporal.io/server/api/adminservice/v1"
	enumsspb "go.temporal.io/server/api/enums/v1"
	persistencespb "go.temporal.io/server/api/persistence/v1"
	replicationspb "go.temporal.io/server/api/replication/v1"
	"go.temporal.io/server/common/log"
	"go.temporal.io/server/common/namespace/nsreplication"
	"go.temporal.io/server/common/persistence"
	"go.temporal.io/server/common/testing/testhooks"

	"github.com/temporalio/s2s-proxy/config"
)

type boundaryMetadataStore struct {
	persistence.MetadataManager
	row *persistencespb.NamespaceDetail
}

func (s *boundaryMetadataStore) GetNamespace(context.Context, *persistence.GetNamespaceRequest) (*persistence.GetNamespaceResponse, error) {
	return &persistence.GetNamespaceResponse{Namespace: s.row, IsGlobalNamespace: true}, nil
}

func (s *boundaryMetadataStore) GetMetadata(context.Context) (*persistence.GetMetadataResponse, error) {
	return &persistence.GetMetadataResponse{}, nil
}

func (s *boundaryMetadataStore) UpdateNamespace(_ context.Context, request *persistence.UpdateNamespaceRequest) error {
	s.row = request.Namespace
	return nil
}

func (s *adminserviceSuite) TestReplicatedNamespaceExportModeBoundaries() {
	for _, tc := range []struct {
		name, modeAtApply, senderMode, rewriteMode, want string
		eager, detachedSource, lateSnapshot              bool
	}{
		{name: "queued snapshot after local write", modeAtApply: "ACTIVE_ONLY", rewriteMode: "ACTIVE_ONLY", want: "ACTIVE_ONLY"},
		{name: "eager snapshot after local write", modeAtApply: "ACTIVE_ONLY", rewriteMode: "ACTIVE_ONLY", want: "ACTIVE_ONLY", eager: true},
		{name: "detach snapshot for enabled receiver", modeAtApply: "ACTIVE_ONLY", rewriteMode: "ACTIVE_ONLY", want: "ACTIVE_ONLY", detachedSource: true},
		{name: "detach snapshot for receiver with key absent", senderMode: "ACTIVE_ONLY", detachedSource: true},
		{name: "buffered default snapshot after a newer disable", modeAtApply: "DISABLED", rewriteMode: "ACTIVE_ONLY", want: "DISABLED", lateSnapshot: true},
	} {
		s.Run(tc.name, func() {
			ctx := s.T().Context()
			id, name := exportModeTestID, "boundary-namespace"
			row := &persistencespb.NamespaceDetail{
				Info:              &persistencespb.NamespaceInfo{Id: id, Name: name},
				Config:            &persistencespb.NamespaceConfig{},
				ReplicationConfig: &persistencespb.NamespaceReplicationConfig{ActiveClusterName: "source", Clusters: []string{"source", "receiver"}},
				ConfigVersion:     10,
			}
			store := &boundaryMetadataStore{row: row}
			policy := testExportPolicy(name, boundaryValue(tc.rewriteMode))
			wantVersion := int64(15)
			if tc.lateSnapshot {
				policy = &namespaceExportPolicy{defaults: config.NamespaceExportModes{"remote": boundaryValue(tc.rewriteMode)}}
				wantVersion = 16
			}
			proxy := s.newAdminServiceProxyServer(adminProxyServerInput{overrides: AdminServiceOverrides{namespaceExportPolicy: policy}}, &ReplicationStreamObserver{})
			cfg := namespaceReplicationConfig("source")
			if tc.detachedSource {
				cfg = replicationConfig("source", "source")
			}
			attrs := &replicationspb.NamespaceTaskAttributes{
				NamespaceOperation: enumsspb.NAMESPACE_OPERATION_UPDATE,
				Id:                 id,
				Info:               &namespacepb.NamespaceInfo{Id: id, Name: name, State: enumspb.NAMESPACE_STATE_REGISTERED, Data: boundaryMode(tc.senderMode)},
				Config:             &namespacepb.NamespaceConfig{},
				ReplicationConfig:  cfg,
				ConfigVersion:      15,
			}
			if tc.eager {
				req := &adminservice.GetNamespaceRequest{Attributes: &adminservice.GetNamespaceRequest_Id{Id: id}}
				s.adminClientMock.EXPECT().GetNamespace(ctx, req).Return(&adminservice.GetNamespaceResponse{
					Info: attrs.Info, Config: attrs.Config, ReplicationConfig: attrs.ReplicationConfig,
					ConfigVersion: attrs.ConfigVersion, IsGlobalNamespace: true,
				}, nil)
				resp, err := proxy.GetNamespace(ctx, req)
				s.Require().NoError(err)
				attrs.Info, attrs.Config, attrs.ReplicationConfig, attrs.ConfigVersion = resp.Info, resp.Config, resp.ReplicationConfig, resp.ConfigVersion
			} else {
				req := &adminservice.GetNamespaceReplicationMessagesRequest{}
				s.adminClientMock.EXPECT().GetNamespaceReplicationMessages(ctx, req).Return(namespaceMessages(attrs), nil)
				resp, err := proxy.GetNamespaceReplicationMessages(ctx, req)
				s.Require().NoError(err)
				attrs = resp.Messages.ReplicationTasks[0].GetNamespaceTaskAttributes()
			}

			s.Equal(tc.rewriteMode, attrs.GetInfo().GetData()[namespaceExportModeKey])
			row.Info.Data = boundaryMode(tc.modeAtApply)
			row.ConfigVersion = 11
			if tc.lateSnapshot {
				row.ReplicationConfig = &persistencespb.NamespaceReplicationConfig{ActiveClusterName: "receiver", Clusters: []string{"receiver"}}
				store.row.ConfigVersion = wantVersion
			}
			executor := nsreplication.NewTaskExecutor("receiver", store, nsreplication.NewNoopDataMerger(), nsreplication.NewDefaultAdmitter(), log.NewTestLogger(), testhooks.TestHooks{})
			s.Require().NoError(executor.Execute(ctx, attrs))
			s.Equal(wantVersion, store.row.GetConfigVersion())
			storedMode, present := store.row.GetInfo().GetData()[namespaceExportModeKey]
			s.Equal(tc.want != "", present)
			s.Equal(tc.want, storedMode)
		})
	}
}

func boundaryMode(mode string) map[string]string {
	if mode == "" {
		return nil
	}
	return map[string]string{namespaceExportModeKey: mode}
}

func boundaryValue(mode string) *string {
	if mode == "" {
		return nil
	}
	return &mode
}
