package config

import (
	"fmt"
	"math"
)

// NamespaceFailoverVersionRewrite is an opt-in migration prototype. Names are
// matched as returned by the upstream cluster, before response translation.
type NamespaceFailoverVersionRewrite struct {
	Inbound  []NamespaceFailoverVersionRule `yaml:"inbound"`
	Outbound []NamespaceFailoverVersionRule `yaml:"outbound"`
}

type NamespaceFailoverVersionRule struct {
	Namespace                    string `yaml:"namespace"`
	TargetCluster                string `yaml:"targetCluster"`
	SourceInitialFailoverVersion int64  `yaml:"sourceInitialFailoverVersion"`
	SourceIncrement              int64  `yaml:"sourceIncrement"`
	TargetInitialFailoverVersion int64  `yaml:"targetInitialFailoverVersion"`
	TargetIncrement              int64  `yaml:"targetIncrement"`
	// MinVersion excludes epochs before this migration attempt.
	MinVersion int64 `yaml:"minVersion"`
}

func (c NamespaceFailoverVersionRewrite) Validate() error {
	for direction, rules := range map[string][]NamespaceFailoverVersionRule{"inbound": c.Inbound, "outbound": c.Outbound} {
		seen := map[string]bool{}
		for _, r := range rules {
			if r.Namespace == "" || r.TargetCluster == "" || r.SourceIncrement <= 0 || r.TargetIncrement <= 0 || r.SourceIncrement > math.MaxInt32 || r.TargetIncrement > math.MaxInt32 || r.SourceInitialFailoverVersion <= 0 || r.SourceInitialFailoverVersion >= r.SourceIncrement || r.TargetInitialFailoverVersion <= 0 || r.TargetInitialFailoverVersion >= r.TargetIncrement || r.TargetInitialFailoverVersion >= r.SourceIncrement || r.MinVersion <= 0 {
				return fmt.Errorf("%s: invalid namespace failover version rule for %q", direction, r.Namespace)
			}
			// The rule's target is the cluster receiving namespace metadata in this
			// direction, so a namespace can have only one rule per direction.
			if seen[r.Namespace] {
				return fmt.Errorf("%s: duplicate namespace failover version rule %q", direction, r.Namespace)
			}
			seen[r.Namespace] = true
			if r.SourceInitialFailoverVersion == r.TargetInitialFailoverVersion {
				return fmt.Errorf("%s: source and target initial versions must differ", direction)
			}
		}
	}
	return nil
}

// NativeVersionCollisionPossible reports whether some failover version can be
// read as locally owned by both clusters: v%SourceIncrement ==
// SourceInitialFailoverVersion and v%TargetIncrement ==
// TargetInitialFailoverVersion. Such a version exists iff both initial
// versions are congruent modulo gcd(SourceIncrement, TargetIncrement).
// Rewritten versions never collide; this covers versions a cluster computes
// natively, such as forced failovers, failovers among target cells, and
// history from before the migration.
func (r NamespaceFailoverVersionRule) NativeVersionCollisionPossible() bool {
	g := gcd(r.SourceIncrement, r.TargetIncrement)
	return r.SourceInitialFailoverVersion%g == r.TargetInitialFailoverVersion%g
}

func gcd(a, b int64) int64 {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}
