package config

import (
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestNamespaceExportModeOverrides(t *testing.T) {
	const id = "11111111-1111-1111-1111-111111111111"
	for _, tt := range []struct {
		name, yaml, err string
	}{
		{name: "absent"},
		{name: "both receivers", yaml: id + ": {local: ACTIVE_ONLY, remote: null}"},
		{name: "missing receiver", yaml: id + ": {local: ACTIVE_ONLY}", err: "must specify both"},
		{name: "unknown receiver", yaml: id + ": {local: ACTIVE_ONLY, peer: null}", err: "must specify both"},
		{name: "namespace name", yaml: "orders: {local: ACTIVE_ONLY, remote: null}", err: "canonical namespace UUID"},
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
			require.NotNil(t, local[id])
			require.Equal(t, "ACTIVE_ONLY", *local[id])
			require.Contains(t, remote, id)
			require.Nil(t, remote[id])
		})
	}
}
