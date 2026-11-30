package proxy

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	namespacepb "go.temporal.io/api/namespace/v1"
	replicationpb "go.temporal.io/api/replication/v1"
	"go.temporal.io/server/api/adminservice/v1"
	replicationspb "go.temporal.io/server/api/replication/v1"
	"go.uber.org/mock/gomock"
)

// Source S (IFV 1, FVI 7) sends namespace metadata to target C (IFV 2, FVI 10).
func testFailoverVersionClusters() failoverVersionClusters {
	return failoverVersionClusters{
		source: clusterVersionInfo{name: "self-hosted", initialFailoverVersion: 1, increment: 7},
		target: clusterVersionInfo{name: "cloud", initialFailoverVersion: 2, increment: 10},
	}
}

func TestFailoverVersionRewrite(t *testing.T) {
	c := testFailoverVersionClusters()
	for _, tc := range []struct {
		name     string
		in, want int64
	}{
		{"source cutover to target", 9, 12},
		{"source-owned version", 8, 8},
		{"target-owned version is idempotent", 12, 12},
		{"skip candidate the source owns", 16, 32},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := c.rewrite(tc.in)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
			again, err := c.rewrite(got)
			require.NoError(t, err)
			require.Equal(t, got, again)
		})
	}

	// Reverse direction: C computes 21 for S; 22 would read as C's own, so 29.
	reverse := failoverVersionClusters{source: c.target, target: c.source}
	got, err := reverse.rewrite(21)
	require.NoError(t, err)
	require.EqualValues(t, 29, got)
}

// Every rewritten version is higher, owned by the target, never owned by the
// source, and passes the ownership check while the target is active.
func TestFailoverVersionRewriteGuarantees(t *testing.T) {
	for _, c := range []failoverVersionClusters{
		testFailoverVersionClusters(),
		{source: clusterVersionInfo{"a", 3, 12}, target: clusterVersionInfo{"b", 7, 1000}},
		{source: clusterVersionInfo{"a", 1, 10}, target: clusterVersionInfo{"b", 2, 1000000}},
	} {
		for v := int64(1); v < 5000; v++ {
			got, err := c.rewrite(v)
			require.NoError(t, err)
			if got == v {
				continue
			}
			require.Greater(t, got, v)
			require.True(t, c.target.owns(got))
			require.False(t, c.source.owns(got))
			require.NoError(t, c.checkOwnership("ns", c.target.name, []string{c.source.name, c.target.name}, got))
		}
	}
}

func TestFailoverVersionCheckOwnership(t *testing.T) {
	c := testFailoverVersionClusters()
	both := []string{"self-hosted", "cloud"}
	for _, tc := range []struct {
		name     string
		active   string
		clusters []string
		version  int64
		wantErr  string
	}{
		{"target active and owns", "cloud", both, 12, ""},
		{"source active, target reads unknown", "self-hosted", both, 29, ""},
		{"source active, target reads as its own", "self-hosted", both, 22, "collides"},
		{"target active without owning", "cloud", both, 9, "not owned"},
		{"namespace not replicated to target", "self-hosted", []string{"self-hosted"}, 22, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := c.checkOwnership("migration", tc.active, tc.clusters, tc.version)
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestFailoverVersionCollisionPossible(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		sourceIFV, sourceFVI int64
		targetIFV, targetFVI int64
		want                 bool
	}{
		{"coprime increments always collide", 1, 7, 2, 10, true},
		{"target increment multiple of source", 1, 10, 2, 1000000, false},
		{"shared factor with distinct residues", 1, 12, 2, 1000000, false},
		{"shared factor with equal residues", 1, 12, 5, 1000000, true},
		{"equal increments", 1, 10, 2, 10, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := failoverVersionClusters{
				source: clusterVersionInfo{"s", tc.sourceIFV, tc.sourceFVI},
				target: clusterVersionInfo{"t", tc.targetIFV, tc.targetFVI},
			}
			require.Equal(t, tc.want, c.collisionPossible())
			// Cross-check against a brute-force search over one lcm period.
			found := false
			for v := int64(1); v <= tc.sourceFVI*tc.targetFVI && !found; v++ {
				found = c.source.owns(v) && c.target.owns(v)
			}
			require.Equal(t, tc.want, found)
		})
	}
}

func TestNewFailoverVersionClusters(t *testing.T) {
	describe := func(name string, ifv, fvi int64) *adminservice.DescribeClusterResponse {
		return &adminservice.DescribeClusterResponse{ClusterName: name, InitialFailoverVersion: ifv, FailoverVersionIncrement: fvi}
	}
	c, err := newFailoverVersionClusters(describe("self-hosted", 1, 7), describe("cloud", 2, 10))
	require.NoError(t, err)
	require.Equal(t, testFailoverVersionClusters(), c)
	for _, tc := range []struct {
		name           string
		source, target *adminservice.DescribeClusterResponse
	}{
		{"missing name", describe("", 1, 7), describe("cloud", 2, 10)},
		{"zero increment", describe("self-hosted", 1, 0), describe("cloud", 2, 10)},
		{"initial version not below increment", describe("self-hosted", 1, 7), describe("cloud", 10, 10)},
		{"same initial version", describe("self-hosted", 2, 7), describe("cloud", 2, 10)},
		{"same cluster", describe("cloud", 1, 7), describe("cloud", 2, 10)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := newFailoverVersionClusters(tc.source, tc.target)
			require.Error(t, err)
		})
	}
}

func namespaceReplicationConfig(active string) *replicationpb.NamespaceReplicationConfig {
	return &replicationpb.NamespaceReplicationConfig{
		ActiveClusterName: active,
		Clusters:          []*replicationpb.ClusterReplicationConfig{{ClusterName: "self-hosted"}, {ClusterName: "cloud"}},
	}
}

// expectDescribeClusters returns S for the source client and C for the reverse
// client. The test server uses one mock for both, so the calls are ordered.
func (s *adminserviceSuite) expectDescribeClusters() {
	gomock.InOrder(
		s.adminClientMock.EXPECT().DescribeCluster(gomock.Any(), gomock.Any()).Return(&adminservice.DescribeClusterResponse{ClusterName: "self-hosted", InitialFailoverVersion: 1, FailoverVersionIncrement: 7}, nil),
		s.adminClientMock.EXPECT().DescribeCluster(gomock.Any(), gomock.Any()).Return(&adminservice.DescribeClusterResponse{ClusterName: "cloud", InitialFailoverVersion: 2, FailoverVersionIncrement: 10}, nil),
	)
}

func (s *adminserviceSuite) TestNamespaceFailoverRewriteBothRetrievalPaths() {
	server := s.newAdminServiceProxyServer(adminProxyServerInput{overrides: AdminServiceOverrides{RewriteNamespaceFailoverVersion: true}}, &ReplicationStreamObserver{})
	s.expectDescribeClusters() // fetched once and cached for both calls
	makeHistory := func() []*replicationpb.FailoverStatus {
		return []*replicationpb.FailoverStatus{{FailoverVersion: 8}, {FailoverVersion: 9}}
	}
	getResp := &adminservice.GetNamespaceResponse{Info: &namespacepb.NamespaceInfo{Name: "migration"}, ReplicationConfig: namespaceReplicationConfig("cloud"), FailoverVersion: 9, FailoverHistory: makeHistory()}
	s.adminClientMock.EXPECT().GetNamespace(context.Background(), &adminservice.GetNamespaceRequest{}).Return(getResp, nil)
	got, err := server.GetNamespace(context.Background(), &adminservice.GetNamespaceRequest{})
	s.NoError(err)
	s.EqualValues(12, got.FailoverVersion)
	s.EqualValues(8, got.FailoverHistory[0].FailoverVersion)
	s.EqualValues(12, got.FailoverHistory[1].FailoverVersion)

	attrs := &replicationspb.NamespaceTaskAttributes{Info: &namespacepb.NamespaceInfo{Name: "migration"}, ReplicationConfig: namespaceReplicationConfig("cloud"), FailoverVersion: 9, FailoverHistory: makeHistory()}
	// After a rollback the source is active again; history entries are still mapped.
	rolledBack := &replicationspb.NamespaceTaskAttributes{Info: &namespacepb.NamespaceInfo{Name: "other"}, ReplicationConfig: namespaceReplicationConfig("self-hosted"), FailoverVersion: 29, FailoverHistory: makeHistory()}
	resp := &adminservice.GetNamespaceReplicationMessagesResponse{Messages: &replicationspb.ReplicationMessages{ReplicationTasks: []*replicationspb.ReplicationTask{
		{Attributes: &replicationspb.ReplicationTask_NamespaceTaskAttributes{NamespaceTaskAttributes: attrs}},
		{Attributes: &replicationspb.ReplicationTask_NamespaceTaskAttributes{NamespaceTaskAttributes: rolledBack}},
	}}}
	s.adminClientMock.EXPECT().GetNamespaceReplicationMessages(context.Background(), &adminservice.GetNamespaceReplicationMessagesRequest{}).Return(resp, nil)
	_, err = server.GetNamespaceReplicationMessages(context.Background(), &adminservice.GetNamespaceReplicationMessagesRequest{})
	s.NoError(err)
	s.EqualValues(12, attrs.FailoverVersion)
	s.EqualValues(12, attrs.FailoverHistory[1].FailoverVersion)
	s.EqualValues(29, rolledBack.FailoverVersion)
	s.EqualValues(12, rolledBack.FailoverHistory[1].FailoverVersion)
}

func (s *adminserviceSuite) TestNamespaceFailoverVersionCollisionRejected() {
	server := s.newAdminServiceProxyServer(adminProxyServerInput{overrides: AdminServiceOverrides{RewriteNamespaceFailoverVersion: true}}, &ReplicationStreamObserver{})
	s.expectDescribeClusters()
	// 22 is owned by the source (22 % 7 == 1) and also by the target (22 % 10 == 2).
	attrs := &replicationspb.NamespaceTaskAttributes{Info: &namespacepb.NamespaceInfo{Name: "migration"}, ReplicationConfig: namespaceReplicationConfig("self-hosted"), FailoverVersion: 22}
	resp := &adminservice.GetNamespaceReplicationMessagesResponse{Messages: &replicationspb.ReplicationMessages{ReplicationTasks: []*replicationspb.ReplicationTask{{Attributes: &replicationspb.ReplicationTask_NamespaceTaskAttributes{NamespaceTaskAttributes: attrs}}}}}
	s.adminClientMock.EXPECT().GetNamespaceReplicationMessages(context.Background(), &adminservice.GetNamespaceReplicationMessagesRequest{}).Return(resp, nil)
	_, err := server.GetNamespaceReplicationMessages(context.Background(), &adminservice.GetNamespaceReplicationMessagesRequest{})
	s.ErrorContains(err, "collides")

	getResp := &adminservice.GetNamespaceResponse{Info: &namespacepb.NamespaceInfo{Name: "migration"}, ReplicationConfig: namespaceReplicationConfig("self-hosted"), FailoverVersion: 22}
	s.adminClientMock.EXPECT().GetNamespace(context.Background(), &adminservice.GetNamespaceRequest{}).Return(getResp, nil)
	_, err = server.GetNamespace(context.Background(), &adminservice.GetNamespaceRequest{})
	s.ErrorContains(err, "collides")
}

func (s *adminserviceSuite) TestNamespaceFailoverRewriteDisabled() {
	server := s.newAdminServiceProxyServer(adminProxyServerInput{}, &ReplicationStreamObserver{})
	// No DescribeCluster calls are expected when the feature is off.
	getResp := &adminservice.GetNamespaceResponse{Info: &namespacepb.NamespaceInfo{Name: "migration"}, ReplicationConfig: namespaceReplicationConfig("cloud"), FailoverVersion: 9}
	s.adminClientMock.EXPECT().GetNamespace(context.Background(), &adminservice.GetNamespaceRequest{}).Return(getResp, nil)
	got, err := server.GetNamespace(context.Background(), &adminservice.GetNamespaceRequest{})
	s.NoError(err)
	s.EqualValues(9, got.FailoverVersion)
}
