package config

import (
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestNamespaceExportModeOverrides(t *testing.T) {
	const name = "orders.account"
	for _, tt := range []struct {
		name, yaml, err string
	}{
		{name: "absent"},
		{name: "both receivers", yaml: name + ": {local: ACTIVE_ONLY, remote: null}"},
		{name: "missing receiver", yaml: name + ": {local: ACTIVE_ONLY}", err: "must specify both"},
		{name: "unknown receiver", yaml: name + ": {local: ACTIVE_ONLY, peer: null}", err: "must specify both"},
		{name: "empty name", yaml: "\"\": {local: ACTIVE_ONLY, remote: null}", err: "local namespace name must be nonempty"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var cfg ClusterConnConfig
			if tt.yaml != "" {
				require.NoError(t, yaml.Unmarshal([]byte("namespaceExportModeOverrides: {"+tt.yaml+"}"), &cfg))
			}
			err := cfg.Validate()
			if tt.err != "" {
				require.ErrorContains(t, err, tt.err)
				return
			}
			require.NoError(t, err)
			local, remote := cfg.NamespaceExportModeOverrides.ReceiverModes()
			if tt.yaml == "" {
				require.Empty(t, local)
				require.Empty(t, remote)
				return
			}
			require.NotNil(t, local[name])
			require.Equal(t, "ACTIVE_ONLY", *local[name])
			require.Contains(t, remote, name)
			require.Nil(t, remote[name])
		})
	}
}

func TestDefaultNamespaceExportModes(t *testing.T) {
	for _, tt := range []struct {
		name, value string
		wantError   bool
	}{
		{name: "unset"},
		{name: "active with remote absent", value: "{local: ACTIVE_ONLY, remote: null}"},
		{name: "both absent", value: "{local: null, remote: null}"},
		{name: "missing receiver", value: "{local: ACTIVE_ONLY}", wantError: true},
		{name: "empty map", value: "{}", wantError: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var cfg ClusterConnConfig
			if tt.value != "" {
				require.NoError(t, yaml.Unmarshal([]byte("defaultNamespaceExportModes: "+tt.value), &cfg))
			}
			if tt.wantError {
				require.ErrorContains(t, cfg.Validate(), "must specify both")
				return
			}
			require.NoError(t, cfg.Validate())
		})
	}
}
