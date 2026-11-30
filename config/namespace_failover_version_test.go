package config

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNamespaceFailoverVersionRewriteValidation(t *testing.T) {
	valid := NamespaceFailoverVersionRule{Namespace: "migration", TargetCluster: "cloud", SourceInitialFailoverVersion: 1, SourceIncrement: 7, TargetInitialFailoverVersion: 2, TargetIncrement: 10, MinVersion: 9}
	require.NoError(t, (NamespaceFailoverVersionRewrite{}).Validate())
	require.NoError(t, (NamespaceFailoverVersionRewrite{Inbound: []NamespaceFailoverVersionRule{valid}}).Validate())
	require.Error(t, (NamespaceFailoverVersionRewrite{Inbound: []NamespaceFailoverVersionRule{valid, valid}}).Validate())
	otherTarget := valid
	otherTarget.TargetCluster = "cloud-2"
	require.Error(t, (NamespaceFailoverVersionRewrite{Inbound: []NamespaceFailoverVersionRule{valid, otherTarget}}).Validate())
	for _, tc := range []struct {
		name   string
		mutate func(*NamespaceFailoverVersionRule)
	}{
		{"missing namespace", func(r *NamespaceFailoverVersionRule) { r.Namespace = "" }},
		{"zero increment", func(r *NamespaceFailoverVersionRule) { r.TargetIncrement = 0 }},
		{"initial version outside range", func(r *NamespaceFailoverVersionRule) { r.TargetInitialFailoverVersion = 10 }},
		{"same cluster identity", func(r *NamespaceFailoverVersionRule) { r.TargetInitialFailoverVersion = 1 }},
		{"missing epoch boundary", func(r *NamespaceFailoverVersionRule) { r.MinVersion = 0 }},
		{"oversized increment", func(r *NamespaceFailoverVersionRule) { r.SourceIncrement = 1 << 40 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rule := valid
			tc.mutate(&rule)
			require.Error(t, (NamespaceFailoverVersionRewrite{Outbound: []NamespaceFailoverVersionRule{rule}}).Validate())
		})
	}
}

func TestNativeVersionCollisionPossible(t *testing.T) {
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
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := NamespaceFailoverVersionRule{SourceInitialFailoverVersion: tc.sourceIFV, SourceIncrement: tc.sourceFVI, TargetInitialFailoverVersion: tc.targetIFV, TargetIncrement: tc.targetFVI}
			require.Equal(t, tc.want, r.NativeVersionCollisionPossible())
			// Cross-check against a brute-force search over one lcm period.
			found := false
			for v := int64(1); v <= tc.sourceFVI*tc.targetFVI && !found; v++ {
				found = v%tc.sourceFVI == tc.sourceIFV && v%tc.targetFVI == tc.targetIFV
			}
			require.Equal(t, tc.want, found)
		})
	}
}

func TestNamespaceFailoverVersionRewriteEnabled(t *testing.T) {
	rule := NamespaceFailoverVersionRule{Namespace: "migration", TargetCluster: "cloud", SourceInitialFailoverVersion: 1, SourceIncrement: 7, TargetInitialFailoverVersion: 2, TargetIncrement: 10, MinVersion: 9}
	rewrite := NamespaceFailoverVersionRewrite{Inbound: []NamespaceFailoverVersionRule{rule}, Outbound: []NamespaceFailoverVersionRule{rule}}
	require.Nil(t, rewrite.InboundRules())
	require.Nil(t, rewrite.OutboundRules())
	rewrite.Enabled = true
	require.Equal(t, []NamespaceFailoverVersionRule{rule}, rewrite.InboundRules())
	require.Equal(t, []NamespaceFailoverVersionRule{rule}, rewrite.OutboundRules())
}
