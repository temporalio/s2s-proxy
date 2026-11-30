package proxy

import (
	"context"
	"fmt"
	"math"
	"slices"

	replicationpb "go.temporal.io/api/replication/v1"
	"go.temporal.io/server/api/adminservice/v1"
	"go.temporal.io/server/common/log/tag"
	"google.golang.org/grpc/metadata"

	"github.com/temporalio/s2s-proxy/common"
	"github.com/temporalio/s2s-proxy/logging"
)

// maxFailoverVersionRewriteAttempts bounds the collision skip loop. Avoiding
// only the source's initial version needs at most one skip.
const maxFailoverVersionRewriteAttempts = 64

type clusterVersionInfo struct {
	name                   string
	initialFailoverVersion int64
	increment              int64
}

// owns mirrors the server's ownership check for a failover version.
func (c clusterVersionInfo) owns(version int64) bool {
	return version%c.increment == c.initialFailoverVersion
}

// failoverVersionClusters describes the cluster answering a request (source)
// and the cluster receiving its namespace metadata (target).
type failoverVersionClusters struct {
	source clusterVersionInfo
	target clusterVersionInfo
}

func newFailoverVersionClusters(source, target *adminservice.DescribeClusterResponse) (failoverVersionClusters, error) {
	c := failoverVersionClusters{
		source: clusterVersionInfo{source.GetClusterName(), source.GetInitialFailoverVersion(), source.GetFailoverVersionIncrement()},
		target: clusterVersionInfo{target.GetClusterName(), target.GetInitialFailoverVersion(), target.GetFailoverVersionIncrement()},
	}
	for _, info := range []clusterVersionInfo{c.source, c.target} {
		if info.name == "" || info.increment <= 0 || info.initialFailoverVersion <= 0 || info.initialFailoverVersion >= info.increment {
			return failoverVersionClusters{}, fmt.Errorf("invalid failover version settings for cluster %q: initial version %d, increment %d", info.name, info.initialFailoverVersion, info.increment)
		}
	}
	if c.source.name == c.target.name || c.source.initialFailoverVersion == c.target.initialFailoverVersion {
		return failoverVersionClusters{}, fmt.Errorf("clusters %q and %q must have different names and initial failover versions", c.source.name, c.target.name)
	}
	return c, nil
}

// collisionPossible reports whether some version is owned by both clusters.
// One exists iff the initial versions are congruent modulo the gcd of the
// increments. Rewritten versions never collide; versions a cluster computes
// itself (forced failovers, failovers among target cells) can.
func (c failoverVersionClusters) collisionPossible() bool {
	a, b := c.source.increment, c.target.increment
	for b != 0 {
		a, b = b, a%b
	}
	return c.source.initialFailoverVersion%a == c.target.initialFailoverVersion%a
}

// rewrite maps a version the source computed for the target to the next
// version the target owns, skipping versions the source would read as its own.
// Other versions are returned unchanged, so the mapping is idempotent.
func (c failoverVersionClusters) rewrite(v int64) (int64, error) {
	s, t := c.source, c.target
	if t.owns(v) || v%s.increment != t.initialFailoverVersion {
		return v, nil
	}
	// Smallest target-owned version above v. Non-zero because v is not target-owned.
	delta := (t.initialFailoverVersion - v%t.increment + t.increment) % t.increment
	if v > math.MaxInt64-delta {
		return 0, fmt.Errorf("failover version overflow: %d", v)
	}
	next := v + delta
	for range maxFailoverVersionRewriteAttempts {
		if !s.owns(next) {
			return next, nil
		}
		if next > math.MaxInt64-t.increment {
			return 0, fmt.Errorf("failover version overflow: %d", next)
		}
		next += t.increment
	}
	return 0, fmt.Errorf("no failover version above %d is owned by %s without colliding with %s", v, t.name, s.name)
}

// checkOwnership requires that the target owns the namespace version exactly
// when it is the active cluster. Namespaces not replicated to the target are
// ignored by it, so they are skipped.
func (c failoverVersionClusters) checkOwnership(ns, active string, clusters []string, v int64) error {
	if !slices.Contains(clusters, c.target.name) {
		return nil
	}
	owns := c.target.owns(v)
	isActive := active == c.target.name
	switch {
	case owns && !isActive:
		return fmt.Errorf("namespace %q failover version %d collides: %s would read it as its own while %s is active", ns, v, c.target.name, active)
	case !owns && isActive:
		return fmt.Errorf("namespace %q failover version %d is not owned by active cluster %s", ns, v, c.target.name)
	}
	return nil
}

// failoverVersionClusters fetches both clusters' failover version settings once
// and caches them; they never change for a cluster. The translation header makes
// a proxy on the path return raw values instead of its FVI override.
func (s *adminServiceProxyServer) failoverVersionClusters(ctx context.Context) (failoverVersionClusters, error) {
	s.failoverVersionClustersMu.Lock()
	defer s.failoverVersionClustersMu.Unlock()
	if s.cachedFailoverVersionClusters != nil {
		return *s.cachedFailoverVersionClusters, nil
	}
	ctx = metadata.AppendToOutgoingContext(ctx, common.RequestTranslationHeaderName, "false")
	source, err := s.adminClient.DescribeCluster(ctx, &adminservice.DescribeClusterRequest{})
	if err != nil {
		return failoverVersionClusters{}, fmt.Errorf("describe source cluster for failover version rewrite: %w", err)
	}
	target, err := s.adminClientReverse.DescribeCluster(ctx, &adminservice.DescribeClusterRequest{})
	if err != nil {
		return failoverVersionClusters{}, fmt.Errorf("describe target cluster for failover version rewrite: %w", err)
	}
	c, err := newFailoverVersionClusters(source, target)
	if err != nil {
		return failoverVersionClusters{}, err
	}
	s.cachedFailoverVersionClusters = &c
	logger := s.loggers.Get(logging.AdminService)
	tags := []tag.Tag{
		tag.NewStringTag("source-cluster", c.source.name), tag.NewInt64("source-initial-version", c.source.initialFailoverVersion), tag.NewInt64("source-increment", c.source.increment),
		tag.NewStringTag("target-cluster", c.target.name), tag.NewInt64("target-initial-version", c.target.initialFailoverVersion), tag.NewInt64("target-increment", c.target.increment),
	}
	logger.Info("Loaded cluster failover version settings for namespace failover version rewrite", tags...)
	if c.collisionPossible() {
		logger.Warn("Failover versions computed outside the proxy rewrite can collide; avoid forced failovers and failovers within the target while connected", tags...)
	}
	return c, nil
}

// rewriteNamespaceFailoverVersion rewrites the namespace failover version and
// failover history in place, then rejects the response if the receiving cluster
// would misread ownership of the version.
func (s *adminServiceProxyServer) rewriteNamespaceFailoverVersion(ctx context.Context, ns string, replicationConfig *replicationpb.NamespaceReplicationConfig, version *int64, history []*replicationpb.FailoverStatus) error {
	if !s.overrides.RewriteNamespaceFailoverVersion {
		return nil
	}
	c, err := s.failoverVersionClusters(ctx)
	if err != nil {
		return err
	}
	before := *version
	after, err := c.rewrite(before)
	if err != nil {
		return err
	}
	// Prepare all changes before mutating the response.
	mapped := make([]int64, len(history))
	for i, item := range history {
		if mapped[i], err = c.rewrite(item.GetFailoverVersion()); err != nil {
			return err
		}
	}
	clusters := make([]string, 0, len(replicationConfig.GetClusters()))
	for _, cluster := range replicationConfig.GetClusters() {
		clusters = append(clusters, cluster.GetClusterName())
	}
	if err := c.checkOwnership(ns, replicationConfig.GetActiveClusterName(), clusters, after); err != nil {
		s.loggers.Get(logging.AdminService).Error("Rejected namespace failover version", tag.WorkflowNamespace(ns), tag.NewInt64("failover-version", after), tag.Error(err))
		return err
	}
	*version = after
	for i, item := range history {
		if item != nil {
			item.FailoverVersion = mapped[i]
		}
	}
	if before != after {
		s.loggers.Get(logging.AdminService).Info("Rewrote namespace failover version", tag.WorkflowNamespace(ns), tag.NewInt64("source-version", before), tag.NewInt64("target-version", after))
	}
	return nil
}
