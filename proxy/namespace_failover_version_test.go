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
func testClusterPair() clusterPair {
	return clusterPair{
		source: clusterInfo{name: "self-hosted", initialFailoverVersion: 1, failoverVersionIncrement: 7},
		target: clusterInfo{name: "cloud", initialFailoverVersion: 2, failoverVersionIncrement: 10},
	}
}

func replicationConfig(active string, clusters ...string) *replicationpb.NamespaceReplicationConfig {
	rc := &replicationpb.NamespaceReplicationConfig{ActiveClusterName: active}
	for _, c := range clusters {
		rc.Clusters = append(rc.Clusters, &replicationpb.ClusterReplicationConfig{ClusterName: c})
	}
	return rc
}

func failoverHistory(versions ...int64) []*replicationpb.FailoverStatus {
	h := make([]*replicationpb.FailoverStatus, len(versions))
	for i, v := range versions {
		h[i] = &replicationpb.FailoverStatus{FailoverVersion: v}
	}
	return h
}

func historyVersions(h []*replicationpb.FailoverStatus) []int64 {
	out := make([]int64, len(h))
	for i, s := range h {
		out[i] = s.GetFailoverVersion()
	}
	return out
}

func TestFailoverVersionPlanRewrite(t *testing.T) {
	c := testClusterPair()
	for _, tc := range []struct {
		name     string
		active   string
		in, want int64
	}{
		{"source cutover to target", "cloud", 9, 12},
		{"target-owned version is idempotent", "cloud", 12, 12},
		{"skip candidate the source owns", "cloud", 16, 32},
		{"source active is unchanged", "self-hosted", 8, 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rc := replicationConfig(tc.active, "self-hosted", "cloud")
			p, err := c.plan("migration", rc, tc.in, nil)
			require.NoError(t, err)
			require.Empty(t, p.outOfScope)
			require.Equal(t, tc.want, p.to)
			again, err := c.plan("migration", rc, p.to, nil)
			require.NoError(t, err)
			require.Equal(t, p.to, again.to)
		})
	}

	// Reverse direction: C computes 21 for S; 22 would read as C's own, so 29.
	reverse := clusterPair{source: c.target, target: c.source}
	p, err := reverse.plan("migration", replicationConfig("self-hosted", "self-hosted", "cloud"), 21, nil)
	require.NoError(t, err)
	require.EqualValues(t, 29, p.to)
}

// Any version the active target does not own is rewritten to a higher version
// the target owns and the source does not, so the plan never rejects it.
func TestFailoverVersionPlanGuarantees(t *testing.T) {
	for _, c := range []clusterPair{
		testClusterPair(),
		{source: clusterInfo{"a", 3, 12}, target: clusterInfo{"b", 7, 1000}},
		{source: clusterInfo{"a", 1, 10}, target: clusterInfo{"b", 2, 1000000}},
	} {
		rc := replicationConfig(c.target.name, c.source.name, c.target.name)
		for v := int64(1); v < 5000; v++ {
			p, err := c.plan("ns", rc, v, nil)
			require.NoError(t, err)
			require.GreaterOrEqual(t, p.to, v)
			require.True(t, c.target.owns(p.to))
			if p.to != v {
				require.False(t, c.source.owns(p.to))
			}
		}
	}
}

// For every valid pair of small increments and initial versions, the rewrite
// skips at most one candidate and never fails.
func TestNextTargetVersionSkipsAtMostOnce(t *testing.T) {
	for sourceFVI := int64(2); sourceFVI <= 14; sourceFVI++ {
		for targetFVI := int64(2); targetFVI <= 14; targetFVI++ {
			for sourceIFV := int64(1); sourceIFV < min(sourceFVI, targetFVI); sourceIFV++ {
				for targetIFV := int64(1); targetIFV < min(sourceFVI, targetFVI); targetIFV++ {
					if sourceIFV == targetIFV {
						continue
					}
					c := clusterPair{source: clusterInfo{"s", sourceIFV, sourceFVI}, target: clusterInfo{"t", targetIFV, targetFVI}}
					for v := int64(1); v <= 2*sourceFVI*targetFVI; v++ {
						if c.target.owns(v) {
							continue
						}
						got, err := c.nextTargetVersion(v)
						require.NoError(t, err)
						first := v + (targetIFV-v%targetFVI+targetFVI)%targetFVI
						require.Contains(t, []int64{first, first + targetFVI}, got)
						require.True(t, c.target.owns(got))
						require.False(t, c.source.owns(got))
					}
				}
			}
		}
	}
}

func TestFailoverVersionPlanScope(t *testing.T) {
	c := testClusterPair()
	for _, tc := range []struct {
		name    string
		rc      *replicationpb.NamespaceReplicationConfig
		version int64
	}{
		{"not replicated to target", replicationConfig("self-hosted", "self-hosted"), 9},
		{"not replicated to source", replicationConfig("cloud", "cloud"), 9},
		{"third cluster", replicationConfig("cloud", "self-hosted", "cloud", "other"), 9},
		{"third cluster active", replicationConfig("other", "self-hosted", "cloud"), 22},
		{"zero version", replicationConfig("cloud", "self-hosted", "cloud"), 0},
		{"negative version", replicationConfig("cloud", "self-hosted", "cloud"), -9},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := failoverHistory(8, tc.version)
			p, err := c.plan("migration", tc.rc, tc.version, h)
			require.NoError(t, err)
			require.NotEmpty(t, p.outOfScope)
			version := tc.version
			p.apply(&version, h)
			require.Equal(t, tc.version, version)
			require.Equal(t, []int64{8, tc.version}, historyVersions(h))
		})
	}
	// Duplicate cluster names count once.
	p, err := c.plan("migration", replicationConfig("cloud", "self-hosted", "cloud", "cloud"), 9, nil)
	require.NoError(t, err)
	require.Empty(t, p.outOfScope)
	require.EqualValues(t, 12, p.to)
}

// Only the last history entry, when it records the rewritten version, changes.
func TestFailoverVersionPlanHistory(t *testing.T) {
	c := testClusterPair()
	rc := replicationConfig("cloud", "self-hosted", "cloud")
	for _, tc := range []struct {
		name      string
		version   int64
		in, want  []int64
		rewritten int64
	}{
		{"last entry records cutover", 9, []int64{1, 2, 8, 9}, []int64{1, 2, 8, 12}, 12},
		{"earlier entries are never mapped", 30, []int64{1, 2, 8, 9, 15, 16, 22, 23, 29, 30}, []int64{1, 2, 8, 9, 15, 16, 22, 23, 29, 32}, 32},
		{"last entry does not record cutover", 9, []int64{1, 2, 8}, []int64{1, 2, 8}, 12},
		{"empty history", 9, nil, []int64{}, 12},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := failoverHistory(tc.in...)
			p, err := c.plan("migration", rc, tc.version, h)
			require.NoError(t, err)
			version := tc.version
			p.apply(&version, h)
			require.Equal(t, tc.rewritten, version)
			require.Equal(t, tc.want, historyVersions(h))
		})
	}
}

func TestFailoverVersionPlanCollision(t *testing.T) {
	c := testClusterPair()
	// 22 is owned by the source (22 % 7 == 1) and also by the target (22 % 10 == 2).
	_, err := c.plan("migration", replicationConfig("self-hosted", "self-hosted", "cloud"), 22, nil)
	require.ErrorContains(t, err, "collides")
	_, err = c.plan("migration", replicationConfig("self-hosted", "self-hosted", "cloud"), 29, nil)
	require.NoError(t, err)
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
			c := clusterPair{
				source: clusterInfo{"s", tc.sourceIFV, tc.sourceFVI},
				target: clusterInfo{"t", tc.targetIFV, tc.targetFVI},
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

func TestNewClusterPair(t *testing.T) {
	describe := func(name string, ifv, fvi int64) *adminservice.DescribeClusterResponse {
		return &adminservice.DescribeClusterResponse{ClusterName: name, InitialFailoverVersion: ifv, FailoverVersionIncrement: fvi}
	}
	c, err := newClusterPair(describe("self-hosted", 1, 7), describe("cloud", 2, 10), true)
	require.NoError(t, err)
	require.Equal(t, testClusterPair(), c)
	for _, tc := range []struct {
		name           string
		source, target *adminservice.DescribeClusterResponse
	}{
		{"missing name", describe("", 1, 7), describe("cloud", 2, 10)},
		{"zero increment", describe("self-hosted", 1, 0), describe("cloud", 2, 10)},
		{"initial version not below increment", describe("self-hosted", 1, 7), describe("cloud", 10, 10)},
		{"target initial version not below source increment", describe("self-hosted", 1, 10), describe("cloud", 10, 20)},
		// Every version cloud could own (1,000,011, 2,000,011, ...) is also owned by self-hosted.
		{"every target version owned by source", describe("self-hosted", 1, 10), describe("cloud", 11, 1000000)},
		{"source initial version not below target increment", describe("self-hosted", 12, 20), describe("cloud", 2, 10)},
		{"same initial version", describe("self-hosted", 2, 7), describe("cloud", 2, 10)},
		{"same cluster", describe("cloud", 1, 7), describe("cloud", 2, 10)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := newClusterPair(tc.source, tc.target, true)
			require.Error(t, err)
		})
	}
}

func namespaceReplicationConfig(active string) *replicationpb.NamespaceReplicationConfig {
	return replicationConfig(active, "self-hosted", "cloud")
}

// expectDescribeClusters returns S for the source client and C for the reverse
// client. The test server uses one mock for both, so the calls are ordered.
func (s *adminserviceSuite) expectDescribeClusters() {
	gomock.InOrder(
		s.adminClientMock.EXPECT().DescribeCluster(gomock.Any(), gomock.Any()).Return(&adminservice.DescribeClusterResponse{ClusterName: "self-hosted", InitialFailoverVersion: 1, FailoverVersionIncrement: 7}, nil),
		s.adminClientMock.EXPECT().DescribeCluster(gomock.Any(), gomock.Any()).Return(&adminservice.DescribeClusterResponse{ClusterName: "cloud", InitialFailoverVersion: 2, FailoverVersionIncrement: 10}, nil),
	)
}

func namespaceTask(name string, rc *replicationpb.NamespaceReplicationConfig, version int64, h []*replicationpb.FailoverStatus) *replicationspb.NamespaceTaskAttributes {
	return &replicationspb.NamespaceTaskAttributes{Info: &namespacepb.NamespaceInfo{Name: name}, ReplicationConfig: rc, FailoverVersion: version, FailoverHistory: h}
}

func namespaceMessages(tasks ...*replicationspb.NamespaceTaskAttributes) *adminservice.GetNamespaceReplicationMessagesResponse {
	resp := &adminservice.GetNamespaceReplicationMessagesResponse{Messages: &replicationspb.ReplicationMessages{}}
	for _, task := range tasks {
		resp.Messages.ReplicationTasks = append(resp.Messages.ReplicationTasks, &replicationspb.ReplicationTask{Attributes: &replicationspb.ReplicationTask_NamespaceTaskAttributes{NamespaceTaskAttributes: task}})
	}
	return resp
}

func (s *adminserviceSuite) TestNamespaceFailoverRewriteBothRetrievalPaths() {
	server := s.newAdminServiceProxyServer(adminProxyServerInput{overrides: AdminServiceOverrides{RewriteNamespaceFailoverVersion: true}}, &ReplicationStreamObserver{})
	s.expectDescribeClusters() // fetched once and cached for both calls
	getResp := &adminservice.GetNamespaceResponse{Info: &namespacepb.NamespaceInfo{Name: "migration"}, ReplicationConfig: namespaceReplicationConfig("cloud"), FailoverVersion: 9, FailoverHistory: failoverHistory(8, 9)}
	s.adminClientMock.EXPECT().GetNamespace(context.Background(), &adminservice.GetNamespaceRequest{}).Return(getResp, nil)
	got, err := server.GetNamespace(context.Background(), &adminservice.GetNamespaceRequest{})
	s.NoError(err)
	s.EqualValues(12, got.FailoverVersion)
	s.Equal([]int64{8, 12}, historyVersions(got.FailoverHistory))

	cutover := namespaceTask("migration", namespaceReplicationConfig("cloud"), 9, failoverHistory(8, 9))
	outOfScope := namespaceTask("other", replicationConfig("self-hosted", "self-hosted"), 9, failoverHistory(8, 9))
	s.adminClientMock.EXPECT().GetNamespaceReplicationMessages(context.Background(), &adminservice.GetNamespaceReplicationMessagesRequest{}).Return(namespaceMessages(cutover, outOfScope), nil)
	_, err = server.GetNamespaceReplicationMessages(context.Background(), &adminservice.GetNamespaceReplicationMessagesRequest{})
	s.NoError(err)
	s.EqualValues(12, cutover.FailoverVersion)
	s.Equal([]int64{8, 12}, historyVersions(cutover.FailoverHistory))
	s.EqualValues(9, outOfScope.FailoverVersion)
	s.Equal([]int64{8, 9}, historyVersions(outOfScope.FailoverHistory))
}

// A rejected batch is returned as an error with no task modified.
func (s *adminserviceSuite) TestNamespaceFailoverVersionCollisionRejectsBatchUnchanged() {
	server := s.newAdminServiceProxyServer(adminProxyServerInput{overrides: AdminServiceOverrides{RewriteNamespaceFailoverVersion: true}}, &ReplicationStreamObserver{})
	s.expectDescribeClusters()
	valid := namespaceTask("migration", namespaceReplicationConfig("cloud"), 9, failoverHistory(8, 9))
	colliding := namespaceTask("colliding", namespaceReplicationConfig("self-hosted"), 22, failoverHistory(15, 22))
	s.adminClientMock.EXPECT().GetNamespaceReplicationMessages(context.Background(), &adminservice.GetNamespaceReplicationMessagesRequest{}).Return(namespaceMessages(valid, colliding), nil)
	_, err := server.GetNamespaceReplicationMessages(context.Background(), &adminservice.GetNamespaceReplicationMessagesRequest{})
	s.ErrorContains(err, "collides")
	s.EqualValues(9, valid.FailoverVersion)
	s.Equal([]int64{8, 9}, historyVersions(valid.FailoverHistory))

	getResp := &adminservice.GetNamespaceResponse{Info: &namespacepb.NamespaceInfo{Name: "colliding"}, ReplicationConfig: namespaceReplicationConfig("self-hosted"), FailoverVersion: 22}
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
