package proxy

import (
	"context"
	"fmt"
	"math"

	replicationpb "go.temporal.io/api/replication/v1"
	"go.temporal.io/server/api/adminservice/v1"
	"go.temporal.io/server/common/log/tag"
	"google.golang.org/grpc/metadata"

	"github.com/temporalio/s2s-proxy/common"
	"github.com/temporalio/s2s-proxy/logging"
)

type clusterInfo struct {
	name                     string
	initialFailoverVersion   int64
	failoverVersionIncrement int64
}

// owns mirrors the server's ownership check for a failover version.
func (c clusterInfo) owns(version int64) bool {
	return version%c.failoverVersionIncrement == c.initialFailoverVersion
}

// clusterPair describes the cluster answering a request (source)
// and the cluster receiving its namespace metadata (target).
type clusterPair struct {
	source clusterInfo
	target clusterInfo
}

func newClusterPair(source, target *adminservice.DescribeClusterResponse, validateFailoverVersions bool) (clusterPair, error) {
	c := clusterPair{
		source: clusterInfo{source.GetClusterName(), source.GetInitialFailoverVersion(), source.GetFailoverVersionIncrement()},
		target: clusterInfo{target.GetClusterName(), target.GetInitialFailoverVersion(), target.GetFailoverVersionIncrement()},
	}
	if c.source.name == "" || c.target.name == "" || c.source.name == c.target.name {
		return clusterPair{}, fmt.Errorf("clusters %q and %q must have distinct nonempty names", c.source.name, c.target.name)
	}
	if !validateFailoverVersions {
		return c, nil
	}
	for _, info := range []clusterInfo{c.source, c.target} {
		if info.failoverVersionIncrement <= 0 || info.initialFailoverVersion <= 0 || info.initialFailoverVersion >= info.failoverVersionIncrement {
			return clusterPair{}, fmt.Errorf("invalid failover version settings for cluster %q: initial version %d, increment %d", info.name, info.initialFailoverVersion, info.failoverVersionIncrement)
		}
	}
	if c.source.initialFailoverVersion == c.target.initialFailoverVersion {
		return clusterPair{}, fmt.Errorf("clusters %q and %q must have different initial failover versions", c.source.name, c.target.name)
	}
	// Each initial version must be below the other cluster's increment. Otherwise
	// every version one cluster owns can also be owned by the other, and no
	// handover can produce a version only the new active cluster owns. Temporal
	// 1.32+ refuses to register such a remote cluster for the same reason.
	for _, pair := range [][2]clusterInfo{{c.source, c.target}, {c.target, c.source}} {
		if pair[0].initialFailoverVersion >= pair[1].failoverVersionIncrement {
			return clusterPair{}, fmt.Errorf("initial failover version %d of cluster %q must be below the failover version increment %d of cluster %q", pair[0].initialFailoverVersion, pair[0].name, pair[1].failoverVersionIncrement, pair[1].name)
		}
	}
	return c, nil
}

// collisionPossible reports whether some version is owned by both clusters.
// One exists iff the initial versions are congruent modulo the gcd of the
// increments. Rewritten versions never collide; versions a cluster computes
// itself (forced failovers, failovers among target cells) can.
func (c clusterPair) collisionPossible() bool {
	a, b := c.source.failoverVersionIncrement, c.target.failoverVersionIncrement
	for b != 0 {
		a, b = b, a%b
	}
	return c.source.initialFailoverVersion%a == c.target.initialFailoverVersion%a
}

// nextTargetVersion returns the smallest version above v that the target owns
// and the source does not. At most one candidate is skipped: adding the target
// increment changes the remainder modulo the source increment unless the source
// increment divides the target increment, and then every candidate's remainder
// is the target's initial version, which differs from the source's because it
// is below the source increment.
func (c clusterPair) nextTargetVersion(v int64) (int64, error) {
	t := c.target
	// Non-zero because v is not target-owned.
	delta := (t.initialFailoverVersion - v%t.failoverVersionIncrement + t.failoverVersionIncrement) % t.failoverVersionIncrement
	if v > math.MaxInt64-delta {
		return 0, fmt.Errorf("failover version overflow: %d", v)
	}
	next := v + delta
	if !c.source.owns(next) {
		return next, nil
	}
	if next > math.MaxInt64-t.failoverVersionIncrement {
		return 0, fmt.Errorf("failover version overflow: %d", next)
	}
	next += t.failoverVersionIncrement
	if c.source.owns(next) {
		// Unreachable for a pair accepted by newClusterPair.
		return 0, fmt.Errorf("no failover version above %d is owned by %s without colliding with %s", v, t.name, c.source.name)
	}
	return next, nil
}

// scopeNotReplicated is the common out-of-scope reason; it is not logged.
const scopeNotReplicated = "namespace is not replicated between the source and target"

// failoverVersionPlan is the decision for one namespace response. The zero
// value leaves the response unchanged.
type failoverVersionPlan struct {
	// outOfScope explains why the namespace is left unchanged and unchecked.
	outOfScope string
	from, to   int64
	// rewriteLastHistory is set when the last failover history entry records
	// the version being rewritten.
	rewriteLastHistory bool
}

func (p failoverVersionPlan) apply(version *int64, history []*replicationpb.FailoverStatus) {
	if p.from == p.to {
		return
	}
	*version = p.to
	if p.rewriteLastHistory {
		history[len(history)-1].FailoverVersion = p.to
	}
}

// plan decides how to rewrite a namespace failover version without mutating
// anything. Only namespaces replicated to exactly the source and target, with
// one of them active and a positive version, are in scope. When the target is
// active but does not own the version, the version becomes the next one the
// target owns; only the last failover history entry is rewritten with it. An
// error means the target would misread ownership of the version.
func (c clusterPair) plan(ns string, replicationConfig *replicationpb.NamespaceReplicationConfig, version int64, history []*replicationpb.FailoverStatus) (failoverVersionPlan, error) {
	unchanged := failoverVersionPlan{from: version, to: version}
	clusters := make(map[string]struct{}, len(replicationConfig.GetClusters()))
	for _, cluster := range replicationConfig.GetClusters() {
		clusters[cluster.GetClusterName()] = struct{}{}
	}
	_, hasSource := clusters[c.source.name]
	_, hasTarget := clusters[c.target.name]
	active := replicationConfig.GetActiveClusterName()
	switch {
	case !hasSource || !hasTarget:
		unchanged.outOfScope = scopeNotReplicated
		return unchanged, nil
	case len(clusters) != 2:
		unchanged.outOfScope = "namespace is replicated to clusters other than the source and target"
		return unchanged, nil
	case version <= 0:
		unchanged.outOfScope = "namespace failover version is not positive"
		return unchanged, nil
	}

	switch active {
	case c.source.name:
		// The source writes at this version, so the target must not read it as its own.
		if c.target.owns(version) {
			return failoverVersionPlan{}, fmt.Errorf("namespace %q failover version %d collides: %s would read it as its own while %s is active", ns, version, c.target.name, active)
		}
		return unchanged, nil
	case c.target.name:
		if c.target.owns(version) {
			return unchanged, nil
		}
		to, err := c.nextTargetVersion(version)
		if err != nil {
			return failoverVersionPlan{}, fmt.Errorf("namespace %q: %w", ns, err)
		}
		return failoverVersionPlan{
			from:               version,
			to:                 to,
			rewriteLastHistory: len(history) > 0 && history[len(history)-1] != nil && history[len(history)-1].GetFailoverVersion() == version,
		}, nil
	default:
		// The server rejects an active cluster outside the cluster list, so this
		// only guards against malformed metadata.
		unchanged.outOfScope = "active cluster is neither the source nor the target"
		return unchanged, nil
	}
}

// loadClusterPair caches both clusters' names and failover version settings.
// The translation header asks proxies on the path to return the raw values.
func (s *adminServiceProxyServer) loadClusterPair(ctx context.Context) (clusterPair, error) {
	s.clusterPairMu.Lock()
	defer s.clusterPairMu.Unlock()
	if s.cachedClusterPair != nil {
		return *s.cachedClusterPair, nil
	}
	ctx = metadata.AppendToOutgoingContext(ctx, common.RequestTranslationHeaderName, "false")
	source, err := s.adminClient.DescribeCluster(ctx, &adminservice.DescribeClusterRequest{})
	if err != nil {
		return clusterPair{}, fmt.Errorf("describe source cluster: %w", err)
	}
	target, err := s.adminClientReverse.DescribeCluster(ctx, &adminservice.DescribeClusterRequest{})
	if err != nil {
		return clusterPair{}, fmt.Errorf("describe target cluster: %w", err)
	}
	c, err := newClusterPair(source, target, s.overrides.RewriteNamespaceFailoverVersion)
	if err != nil {
		return clusterPair{}, err
	}
	s.cachedClusterPair = &c
	if !s.overrides.RewriteNamespaceFailoverVersion {
		return c, nil
	}
	logger := s.loggers.Get(logging.AdminService)
	tags := []tag.Tag{
		tag.NewStringTag("source-cluster", c.source.name), tag.NewInt64("source-initial-version", c.source.initialFailoverVersion), tag.NewInt64("source-increment", c.source.failoverVersionIncrement),
		tag.NewStringTag("target-cluster", c.target.name), tag.NewInt64("target-initial-version", c.target.initialFailoverVersion), tag.NewInt64("target-increment", c.target.failoverVersionIncrement),
	}
	logger.Info("Loaded cluster failover version settings for namespace failover version rewrite", tags...)
	if c.collisionPossible() {
		logger.Warn("Failover versions computed outside the proxy rewrite can collide; avoid forced failovers and failovers within the target while connected", tags...)
	}
	return c, nil
}

// planNamespaceFailoverVersion returns the unchanged plan when the rewrite is
// disabled. It logs namespaces left out of scope for an unsupported topology
// and rejected versions.
func (s *adminServiceProxyServer) planNamespaceFailoverVersion(ctx context.Context, ns string, replicationConfig *replicationpb.NamespaceReplicationConfig, version int64, history []*replicationpb.FailoverStatus) (failoverVersionPlan, error) {
	if !s.overrides.RewriteNamespaceFailoverVersion {
		return failoverVersionPlan{from: version, to: version}, nil
	}
	c, err := s.loadClusterPair(ctx)
	if err != nil {
		return failoverVersionPlan{}, err
	}
	p, err := c.plan(ns, replicationConfig, version, history)
	logger := s.loggers.Get(logging.AdminService)
	switch {
	case err != nil:
		logger.Error("Rejected namespace failover version", tag.WorkflowNamespace(ns), tag.NewInt64("failover-version", version), tag.Error(err))
	case p.outOfScope != "" && p.outOfScope != scopeNotReplicated:
		logger.Warn("Namespace failover version left unchanged", tag.WorkflowNamespace(ns), tag.NewInt64("failover-version", version), tag.NewStringTag("reason", p.outOfScope))
	case p.from != p.to:
		logger.Info("Rewrote namespace failover version", tag.WorkflowNamespace(ns), tag.NewInt64("source-version", p.from), tag.NewInt64("target-version", p.to))
	}
	return p, err
}
