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
		name, startMode, modeAtApply, senderMode, expectedMode string
		eager, detach                                          bool
	}{
		{name: "stable receiver control", startMode: "ACTIVE_ONLY", modeAtApply: "ACTIVE_ONLY", expectedMode: "ACTIVE_ONLY"},
		{name: "queued Start overlap", modeAtApply: "ACTIVE_ONLY", expectedMode: "ACTIVE_ONLY"},
		{name: "eager Start overlap", modeAtApply: "ACTIVE_ONLY", expectedMode: "ACTIVE_ONLY", eager: true},
		{name: "detach into enabled receiver", startMode: "ACTIVE_ONLY", modeAtApply: "ACTIVE_ONLY", expectedMode: "ACTIVE_ONLY", detach: true},
		{name: "detach into receiver with key absent", senderMode: "ACTIVE_ONLY", detach: true},
	} {
		s.Run(tc.name, func() {
			ctx := s.T().Context()
			id, name := "11111111-1111-1111-1111-111111111111", "boundary-namespace"
			row := &persistencespb.NamespaceDetail{
				Info:              &persistencespb.NamespaceInfo{Id: id, Name: name, Data: boundaryMode(tc.startMode)},
				Config:            &persistencespb.NamespaceConfig{},
				ReplicationConfig: &persistencespb.NamespaceReplicationConfig{ActiveClusterName: "self-hosted", Clusters: []string{"self-hosted", "cloud"}},
				ConfigVersion:     10,
			}
			store := &boundaryMetadataStore{row: row}
			proxy := s.newAdminServiceProxyServer(adminProxyServerInput{overrides: AdminServiceOverrides{
				NamespaceExportModes: map[string]*string{name: boundaryValue(tc.expectedMode)},
			}}, &ReplicationStreamObserver{})
			cfg := namespaceReplicationConfig("self-hosted")
			if tc.detach {
				cfg = replicationConfig("self-hosted", "self-hosted")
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

			// Apply a local config write after the proxy built the response, then let
			// the actual replication receiver apply the newer response.
			store.row.Info.Data = boundaryMode(tc.modeAtApply)
			store.row.ConfigVersion++
			executor := nsreplication.NewTaskExecutor("cloud", store, nsreplication.NewNoopDataMerger(), nsreplication.NewDefaultAdmitter(), log.NewTestLogger(), testhooks.TestHooks{})
			s.Require().NoError(executor.Execute(ctx, attrs))
			s.EqualValues(15, store.row.GetConfigVersion())
			storedMode, present := store.row.GetInfo().GetData()[namespaceExportModeKey]
			s.Equal(tc.expectedMode != "", present)
			s.Equal(tc.expectedMode, storedMode)
		})
	}
}

func (s *adminserviceSuite) TestLateDefaultExportSnapshotAfterConfirm() {
	ctx := s.T().Context()
	id, name := exportModeTestID, "boundary-namespace"
	active := "ACTIVE_ONLY"
	proxy := s.newAdminServiceProxyServer(adminProxyServerInput{overrides: AdminServiceOverrides{
		DefaultNamespaceExportModes: &[2]*string{&active, nil},
	}}, &ReplicationStreamObserver{})
	req := &adminservice.GetNamespaceReplicationMessagesRequest{}
	attrs := &replicationspb.NamespaceTaskAttributes{
		NamespaceOperation: enumsspb.NAMESPACE_OPERATION_UPDATE,
		Id:                 id,
		Info:               &namespacepb.NamespaceInfo{Id: id, Name: name, State: enumspb.NAMESPACE_STATE_REGISTERED},
		Config:             &namespacepb.NamespaceConfig{},
		ReplicationConfig:  namespaceReplicationConfig("self-hosted"),
		ConfigVersion:      15,
	}
	s.adminClientMock.EXPECT().GetNamespaceReplicationMessages(ctx, req).Return(namespaceMessages(attrs), nil)
	resp, err := proxy.GetNamespaceReplicationMessages(ctx, req)
	s.Require().NoError(err)
	task := resp.GetMessages().GetReplicationTasks()[0].GetNamespaceTaskAttributes()
	s.Require().Equal(active, task.GetInfo().GetData()[namespaceExportModeKey])

	store := &boundaryMetadataStore{row: &persistencespb.NamespaceDetail{
		Info:              &persistencespb.NamespaceInfo{Id: id, Name: name, Data: boundaryMode("DISABLED")},
		Config:            &persistencespb.NamespaceConfig{},
		ReplicationConfig: &persistencespb.NamespaceReplicationConfig{ActiveClusterName: "cloud", Clusters: []string{"cloud"}},
		ConfigVersion:     16,
	}}
	executor := nsreplication.NewTaskExecutor("cloud", store, nsreplication.NewNoopDataMerger(), nsreplication.NewDefaultAdmitter(), log.NewTestLogger(), testhooks.TestHooks{})
	s.Require().NoError(executor.Execute(ctx, task))
	s.Equal("DISABLED", store.row.GetInfo().GetData()[namespaceExportModeKey])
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
