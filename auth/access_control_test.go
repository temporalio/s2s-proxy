package auth

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNewNamespaceAccessControl(t *testing.T) {
	cases := []struct {
		name    string
		allowed []string
		input   string
		expect  bool
	}{
		{name: "empty list allows any namespace", allowed: nil, input: "anything", expect: true},
		{name: "empty list allows empty namespace", allowed: nil, input: "", expect: true},
		{name: "listed namespace is allowed", allowed: []string{"ns1"}, input: "ns1", expect: true},
		{name: "unlisted namespace is denied", allowed: []string{"ns1"}, input: "ns2", expect: false},
		{name: "empty namespace is allowed with a list", allowed: []string{"ns1"}, input: "", expect: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			require.Equal(t, c.expect, NewNamespaceAccessControl(c.allowed).IsAllowed(c.input))
		})
	}
}

func TestNewNamespaceAccessControlKeepsInput(t *testing.T) {
	backing := []string{"ns1", "sentinel"}
	allowed := backing[:1]
	NewNamespaceAccessControl(allowed)
	require.Equal(t, []string{"ns1", "sentinel"}, backing)
}

func TestNewAccesControlDoesNotAllowEmptyName(t *testing.T) {
	require.False(t, NewAccesControl([]string{"Method"}).IsAllowed(""))
}
