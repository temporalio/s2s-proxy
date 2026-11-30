package proxy

import (
	"fmt"
	"math"

	replicationpb "go.temporal.io/api/replication/v1"
	"go.temporal.io/server/common/log/tag"

	"github.com/temporalio/s2s-proxy/config"
	"github.com/temporalio/s2s-proxy/logging"
)

// maxFailoverVersionRewriteAttempts bounds the collision skip loop. With only the
// source's initial version to avoid, a validated rule needs at most one skip.
const maxFailoverVersionRewriteAttempts = 64

// ownsFailoverVersion mirrors the server's ownership check: a cluster treats a
// version as its own when version % increment == initial failover version.
func ownsFailoverVersion(version, initialFailoverVersion, increment int64) bool {
	return version%increment == initialFailoverVersion
}

// rewriteFailoverVersion preserves native target epochs and historical source
// epochs. Only source-generated target-owned epochs are mapped. The mapping is
// stateless, deterministic and idempotent; it never changes workflow payloads.
func rewriteFailoverVersion(v int64, r config.NamespaceFailoverVersionRule) (int64, error) {
	if err := (config.NamespaceFailoverVersionRewrite{Inbound: []config.NamespaceFailoverVersionRule{r}}).Validate(); err != nil {
		return 0, err
	}
	if v < r.MinVersion || ownsFailoverVersion(v, r.TargetInitialFailoverVersion, r.TargetIncrement) || v%r.SourceIncrement != r.TargetInitialFailoverVersion {
		return v, nil
	}
	// Smallest target-owned version above v. Non-zero because v is not target-owned.
	delta := (r.TargetInitialFailoverVersion - v%r.TargetIncrement + r.TargetIncrement) % r.TargetIncrement
	if v > math.MaxInt64-delta {
		return 0, fmt.Errorf("failover version overflow: %d", v)
	}
	next := v + delta
	// Each step stays target-owned; skip candidates the source would read as its own.
	for range maxFailoverVersionRewriteAttempts {
		if !ownsFailoverVersion(next, r.SourceInitialFailoverVersion, r.SourceIncrement) {
			return next, nil
		}
		if next > math.MaxInt64-r.TargetIncrement {
			return 0, fmt.Errorf("failover version overflow: %d", next)
		}
		next += r.TargetIncrement
	}
	return 0, fmt.Errorf("no target failover version above %d avoids a source collision", v)
}

// checkFailoverVersionOwnership enforces that the receiving cluster (the rule's
// target) owns the namespace version exactly when it is the active cluster.
// Forwarding a version that fails this check would let the receiver misread
// ownership of the events written at it, so the response is rejected instead.
func checkFailoverVersionOwnership(ns, active string, v int64, r config.NamespaceFailoverVersionRule) error {
	owns := ownsFailoverVersion(v, r.TargetInitialFailoverVersion, r.TargetIncrement)
	isActive := active == r.TargetCluster
	switch {
	case owns && !isActive:
		return fmt.Errorf("namespace %q failover version %d collides: %s would read it as its own while %s is active", ns, v, r.TargetCluster, active)
	case !owns && isActive:
		return fmt.Errorf("namespace %q failover version %d is not owned by active cluster %s; check the rewrite rule", ns, v, r.TargetCluster)
	}
	return nil
}

func (s *adminServiceProxyServer) rewriteNamespaceFailoverVersion(ns, active string, version *int64, history []*replicationpb.FailoverStatus) error {
	for _, rule := range s.overrides.NamespaceFailoverVersionRules {
		if rule.Namespace != ns {
			continue
		}
		before := *version
		after := before
		var mapped []int64
		if rule.TargetCluster == active {
			var err error
			after, err = rewriteFailoverVersion(before, rule)
			if err != nil {
				return err
			}
			// Prepare all changes before mutating the response.
			mapped = make([]int64, len(history))
			for i, item := range history {
				mapped[i], err = rewriteFailoverVersion(item.GetFailoverVersion(), rule)
				if err != nil {
					return err
				}
			}
		}
		if err := checkFailoverVersionOwnership(ns, active, after, rule); err != nil {
			s.loggers.Get(logging.AdminService).Error("Rejected namespace failover version", tag.WorkflowNamespace(ns), tag.NewInt64("failover-version", after), tag.Error(err))
			return err
		}
		*version = after
		for i, item := range history {
			if item != nil && mapped != nil {
				item.FailoverVersion = mapped[i]
			}
		}
		if before != after {
			s.loggers.Get(logging.AdminService).Info("Rewrote namespace handover failover version", tag.WorkflowNamespace(ns), tag.NewInt64("source-version", before), tag.NewInt64("target-version", after))
		}
	}
	return nil
}

// warnNativeVersionCollisions logs rules whose clusters can both read some
// natively computed version as their own. Planned handovers through the proxy
// stay safe; forced failovers and target-side failovers while connected do not.
func (s *adminServiceProxyServer) warnNativeVersionCollisions() {
	for _, rule := range s.overrides.NamespaceFailoverVersionRules {
		if rule.NativeVersionCollisionPossible() {
			s.loggers.Get(logging.AdminService).Warn("Namespace failover versions computed outside the proxy rewrite can collide; avoid forced failovers and target-side failovers while connected",
				tag.WorkflowNamespace(rule.Namespace), tag.NewStringTag("target-cluster", rule.TargetCluster),
				tag.NewInt64("source-initial-version", rule.SourceInitialFailoverVersion), tag.NewInt64("source-increment", rule.SourceIncrement),
				tag.NewInt64("target-initial-version", rule.TargetInitialFailoverVersion), tag.NewInt64("target-increment", rule.TargetIncrement))
		}
	}
}
