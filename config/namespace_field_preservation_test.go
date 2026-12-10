package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestNamespaceFieldPreservationRejectsUnknownReceiver(t *testing.T) {
	file := filepath.Join(t.TempDir(), "proxy.yaml")
	require.NoError(t, os.WriteFile(file, []byte("preserveNamespaceFields: {peer: [info.description]}"), 0o600))
	_, err := LoadConfig[ClusterConnConfig](file)
	require.ErrorContains(t, err, "field peer not found")
}

func TestNamespaceFieldPreservationValidate(t *testing.T) {
	cases := []struct {
		name            string
		yaml            string
		wantErrorPath   string
		wantErrorDetail string
	}{
		{name: "omitted"},
		{name: "empty policy", yaml: `preserveNamespaceFields: {}`},
		{name: "empty lists", yaml: `preserveNamespaceFields: {local: [], remote: []}`},
		{name: "local only", yaml: `preserveNamespaceFields: {local: [info.description]}`},
		{name: "remote only", yaml: `preserveNamespaceFields: {remote: [info.data.owner]}`},
		{
			name: "explicit null selector", yaml: `preserveNamespaceFields: {local: [info.description, null]}`,
			wantErrorPath: "preserveNamespaceFields.local[1]", wantErrorDetail: "null",
		},
		{
			name: "same selector in both lists",
			yaml: `
preserveNamespaceFields:
  local: [info.description, info.data.team.owner]
  remote: [info.description]
`,
		},
		{
			name: "dotted keys are literal and case sensitive",
			yaml: `preserveNamespaceFields: {local: [info.data.team.owner, info.data.team.Owner]}`,
		},
		{
			name: "local list can use a name allowlist",
			yaml: `
preserveNamespaceFields: {local: [info.description]}
aclPolicy: {allowedNamespaces: [orders]}
`,
		},
		{
			name: "remote list can use an empty name allowlist",
			yaml: `
preserveNamespaceFields: {remote: [info.description]}
aclPolicy: {allowedNamespaces: []}
`,
		},
		{
			name:            "namespace name is unsupported",
			yaml:            `preserveNamespaceFields: {local: [info.name]}`,
			wantErrorPath:   "preserveNamespaceFields.local[0]",
			wantErrorDetail: "info.name",
		},
		{
			name:            "selector names are case sensitive",
			yaml:            `preserveNamespaceFields: {remote: [info.data.owner, info.Description]}`,
			wantErrorPath:   "preserveNamespaceFields.remote[1]",
			wantErrorDetail: "info.Description",
		},
		{
			name:            "whole data map is unsupported",
			yaml:            `preserveNamespaceFields: {local: [info.data]}`,
			wantErrorPath:   "preserveNamespaceFields.local[0]",
			wantErrorDetail: "info.data",
		},
		{
			name:            "empty data key",
			yaml:            `preserveNamespaceFields: {local: [info.data.]}`,
			wantErrorPath:   "preserveNamespaceFields.local[0]",
			wantErrorDetail: "info.data.",
		},
		{
			name:            "blank data key",
			yaml:            `preserveNamespaceFields: {remote: ['info.data. ']}`,
			wantErrorPath:   "preserveNamespaceFields.remote[0]",
			wantErrorDetail: "info.data. ",
		},
		{
			name:            "wildcard data key",
			yaml:            `preserveNamespaceFields: {remote: [info.data.team.*]}`,
			wantErrorPath:   "preserveNamespaceFields.remote[0]",
			wantErrorDetail: "info.data.team.*",
		},
		{
			name:            "duplicate description in one list",
			yaml:            `preserveNamespaceFields: {local: [info.description, info.description]}`,
			wantErrorPath:   "preserveNamespaceFields.local[1]",
			wantErrorDetail: "info.description",
		},
		{
			name:            "duplicate map key in one list",
			yaml:            `preserveNamespaceFields: {remote: [info.data.team.owner, info.data.team.owner]}`,
			wantErrorPath:   "preserveNamespaceFields.remote[1]",
			wantErrorDetail: "info.data.team.owner",
		},
		{
			name: "remote list conflicts with a name allowlist",
			yaml: `
preserveNamespaceFields: {remote: [info.description]}
aclPolicy: {allowedNamespaces: [orders]}
`,
			wantErrorPath:   "preserveNamespaceFields.remote",
			wantErrorDetail: "aclPolicy.allowedNamespaces",
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			var cfg ClusterConnConfig
			require.NoError(t, yaml.Unmarshal([]byte(tt.yaml), &cfg))

			err := cfg.Validate()
			if tt.wantErrorPath == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErrorPath)
			require.ErrorContains(t, err, tt.wantErrorDetail)
		})
	}
}
