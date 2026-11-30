package proxy

import (
	"context"
	"math"
	"testing"

	"github.com/stretchr/testify/require"
	namespacepb "go.temporal.io/api/namespace/v1"
	replicationpb "go.temporal.io/api/replication/v1"
	"go.temporal.io/server/api/adminservice/v1"
	replicationspb "go.temporal.io/server/api/replication/v1"

	"github.com/temporalio/s2s-proxy/config"
)

func testFailoverRule() config.NamespaceFailoverVersionRule {
	return config.NamespaceFailoverVersionRule{Namespace: "prototype", TargetCluster: "cloud", SourceInitialFailoverVersion: 1, SourceIncrement: 7, TargetInitialFailoverVersion: 2, TargetIncrement: 10, MinVersion: 9}
}

func TestRewriteFailoverVersion(t *testing.T) {
	r := testFailoverRule()
	for _, tc := range []struct {
		name     string
		in, want int64
	}{
		{"cutover", 9, 12}, {"source history", 8, 8}, {"before migration", 2, 2},
		{"native target replay", 12, 12}, {"skip candidate owned by source", 16, 32},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := rewriteFailoverVersion(tc.in, r)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
			again, err := rewriteFailoverVersion(got, r)
			require.NoError(t, err)
			require.Equal(t, got, again)
		})
	}
	r.MinVersion = 1
	r.SourceIncrement = 1000005
	r.SourceInitialFailoverVersion = 214689
	r.TargetIncrement = 1000000
	r.TargetInitialFailoverVersion = 100000
	got, err := rewriteFailoverVersion(6100030, r)
	require.NoError(t, err)
	require.EqualValues(t, 7100000, got)
	r = testFailoverRule()
	r.SourceIncrement = 3
	r.SourceInitialFailoverVersion = 1
	r.TargetInitialFailoverVersion = 2
	r.TargetIncrement = 7
	r.MinVersion = 1
	_, err = rewriteFailoverVersion(math.MaxInt64-2, r)
	require.Error(t, err)
}

// Every rewritten version is higher, target-owned, and never read by the source
// as its own; it always passes the ownership guard with the target active.
func TestRewriteFailoverVersionGuarantees(t *testing.T) {
	r := testFailoverRule()
	r.MinVersion = 1
	for v := int64(1); v < 5000; v++ {
		got, err := rewriteFailoverVersion(v, r)
		require.NoError(t, err)
		if got == v {
			continue
		}
		require.Greater(t, got, v)
		require.True(t, ownsFailoverVersion(got, r.TargetInitialFailoverVersion, r.TargetIncrement))
		require.False(t, ownsFailoverVersion(got, r.SourceInitialFailoverVersion, r.SourceIncrement))
		require.NoError(t, checkFailoverVersionOwnership(r.Namespace, r.TargetCluster, got, r))
	}
}

func TestCheckFailoverVersionOwnership(t *testing.T) {
	r := testFailoverRule()
	for _, tc := range []struct {
		name    string
		active  string
		version int64
		wantErr string
	}{
		{"target active and owns", "cloud", 12, ""},
		{"source active, target reads unknown", "self-hosted", 29, ""},
		{"source active, target reads as its own", "self-hosted", 22, "collides"},
		{"target active without owning", "cloud", 9, "not owned"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkFailoverVersionOwnership(r.Namespace, tc.active, tc.version, r)
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func (s *adminserviceSuite) TestNamespaceFailoverRewriteBothRetrievalPaths() {
	rule := testFailoverRule()
	makeHistory := func() []*replicationpb.FailoverStatus {
		return []*replicationpb.FailoverStatus{{FailoverVersion: 8}, {FailoverVersion: 9}}
	}
	server := s.newAdminServiceProxyServer(adminProxyServerInput{overrides: AdminServiceOverrides{NamespaceFailoverVersionRules: []config.NamespaceFailoverVersionRule{rule}}}, &ReplicationStreamObserver{})
	getResp := &adminservice.GetNamespaceResponse{Info: &namespacepb.NamespaceInfo{Name: "prototype"}, ReplicationConfig: &replicationpb.NamespaceReplicationConfig{ActiveClusterName: "cloud"}, FailoverVersion: 9, FailoverHistory: makeHistory()}
	s.adminClientMock.EXPECT().GetNamespace(context.Background(), &adminservice.GetNamespaceRequest{}).Return(getResp, nil)
	got, err := server.GetNamespace(context.Background(), &adminservice.GetNamespaceRequest{})
	s.NoError(err)
	s.EqualValues(12, got.FailoverVersion)
	s.EqualValues(8, got.FailoverHistory[0].FailoverVersion)
	s.EqualValues(12, got.FailoverHistory[1].FailoverVersion)
	attrs := &replicationspb.NamespaceTaskAttributes{Info: &namespacepb.NamespaceInfo{Name: "prototype"}, ReplicationConfig: &replicationpb.NamespaceReplicationConfig{ActiveClusterName: "cloud"}, FailoverVersion: 9, FailoverHistory: makeHistory()}
	untouched := &replicationspb.NamespaceTaskAttributes{Info: &namespacepb.NamespaceInfo{Name: "other"}, ReplicationConfig: &replicationpb.NamespaceReplicationConfig{ActiveClusterName: "cloud"}, FailoverVersion: 9}
	resp := &adminservice.GetNamespaceReplicationMessagesResponse{Messages: &replicationspb.ReplicationMessages{ReplicationTasks: []*replicationspb.ReplicationTask{{Attributes: &replicationspb.ReplicationTask_NamespaceTaskAttributes{NamespaceTaskAttributes: attrs}}, {Attributes: &replicationspb.ReplicationTask_NamespaceTaskAttributes{NamespaceTaskAttributes: untouched}}}}}
	s.adminClientMock.EXPECT().GetNamespaceReplicationMessages(context.Background(), &adminservice.GetNamespaceReplicationMessagesRequest{}).Return(resp, nil)
	_, err = server.GetNamespaceReplicationMessages(context.Background(), &adminservice.GetNamespaceReplicationMessagesRequest{})
	s.NoError(err)
	s.EqualValues(12, attrs.FailoverVersion)
	s.EqualValues(12, attrs.FailoverHistory[1].FailoverVersion)
	s.EqualValues(9, untouched.FailoverVersion)
}

func (s *adminserviceSuite) TestNamespaceFailoverVersionCollisionRejected() {
	rule := testFailoverRule()
	server := s.newAdminServiceProxyServer(adminProxyServerInput{overrides: AdminServiceOverrides{NamespaceFailoverVersionRules: []config.NamespaceFailoverVersionRule{rule}}}, &ReplicationStreamObserver{})
	// 22 is source-owned (22 % 7 == 1) but the target would also read it as its own (22 % 10 == 2).
	attrs := &replicationspb.NamespaceTaskAttributes{Info: &namespacepb.NamespaceInfo{Name: "prototype"}, ReplicationConfig: &replicationpb.NamespaceReplicationConfig{ActiveClusterName: "self-hosted"}, FailoverVersion: 22}
	resp := &adminservice.GetNamespaceReplicationMessagesResponse{Messages: &replicationspb.ReplicationMessages{ReplicationTasks: []*replicationspb.ReplicationTask{{Attributes: &replicationspb.ReplicationTask_NamespaceTaskAttributes{NamespaceTaskAttributes: attrs}}}}}
	s.adminClientMock.EXPECT().GetNamespaceReplicationMessages(context.Background(), &adminservice.GetNamespaceReplicationMessagesRequest{}).Return(resp, nil)
	_, err := server.GetNamespaceReplicationMessages(context.Background(), &adminservice.GetNamespaceReplicationMessagesRequest{})
	s.ErrorContains(err, "collides")

	getResp := &adminservice.GetNamespaceResponse{Info: &namespacepb.NamespaceInfo{Name: "prototype"}, ReplicationConfig: &replicationpb.NamespaceReplicationConfig{ActiveClusterName: "self-hosted"}, FailoverVersion: 22}
	s.adminClientMock.EXPECT().GetNamespace(context.Background(), &adminservice.GetNamespaceRequest{}).Return(getResp, nil)
	_, err = server.GetNamespace(context.Background(), &adminservice.GetNamespaceRequest{})
	s.ErrorContains(err, "collides")
}
