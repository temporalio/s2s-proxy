package config

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.temporal.io/proxy/pkg/validation"
)

func TestS2SProxyConfigValidate(t *testing.T) {
	cases := []struct {
		name string
		cfg  S2SProxyConfig
		want validation.Errors
	}{
		{
			name: "no cluster connections",
		},
		{
			name: "connection with no encryption block",
			cfg: S2SProxyConfig{
				ClusterConnections: []ClusterConnConfig{{Name: "cluster-a"}},
			},
		},
		{
			name: "valid encryption block",
			cfg: S2SProxyConfig{
				ClusterConnections: []ClusterConnConfig{{
					Name: "cluster-a",
					EncryptionConfig: EncryptionConfig{
						Enabled:          true,
						NamespaceBinding: NamespaceBindingOff,
						Default:          &KeyPolicy{URI: "awskms://primary", Duration: time.Hour},
					},
				}},
			},
		},
		{
			name: "every error carries a path back to its field",
			cfg: S2SProxyConfig{
				ClusterConnections: []ClusterConnConfig{{
					Name: "cluster-a",
					EncryptionConfig: EncryptionConfig{
						Enabled:          true,
						NamespaceBinding: NamespaceBindingOff,
						CacheSize:        -1,
						Default: &KeyPolicy{
							URI:         "vault://primary",
							DecryptURIs: []string{"vault://retired"},
							Duration:    time.Hour,
						},
						Overrides: map[string]KeyPolicy{
							"tenant-a": {URI: "vault://tenant", Duration: time.Hour},
						},
					},
				}},
			},
			want: validation.Errors{
				{
					Subject: "clusterConnections[0].encryption",
					Field:   "cacheSize",
					Message: "not greater than or equal to 0",
				},
				{
					Subject: "clusterConnections[0].encryption.default",
					Field:   "uri",
					Message: invalidURI("vault://primary"),
				},
				{
					Subject: "clusterConnections[0].encryption.default.decryptURIs[0]",
					Message: invalidURI("vault://retired"),
				},
				{
					Subject: "clusterConnections[0].encryption.overrides[tenant-a]",
					Field:   "uri",
					Message: invalidURI("vault://tenant"),
				},
			},
		},
		{
			name: "connections are reported by index",
			cfg: S2SProxyConfig{
				ClusterConnections: []ClusterConnConfig{
					{Name: "cluster-a"},
					{
						Name: "cluster-b",
						EncryptionConfig: EncryptionConfig{
							NamespaceBinding: NamespaceBindingOff,
							Default:          &KeyPolicy{URI: "vault://b", Duration: time.Hour},
						},
					},
					{
						Name:             "cluster-c",
						EncryptionConfig: EncryptionConfig{Enabled: true},
					},
				},
			},
			want: validation.Errors{
				{
					Subject: "clusterConnections[1].encryption.default",
					Field:   "uri",
					Message: invalidURI("vault://b"),
				},
				{
					Subject: "clusterConnections[2].encryption",
					Field:   "default",
					Message: "is required",
				},
			},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := c.cfg.Validate()
			if c.want == nil {
				require.NoError(t, err)
				return
			}

			requireErrors(t, err, c.want)
		})
	}
}

// TestS2SProxyConfigValidateFromYAML runs the whole path an operator hits: a
// config file with a typo in a key URI, loaded and then validated.
func TestS2SProxyConfigValidateFromYAML(t *testing.T) {
	path := writeYAML(t, `
clusterConnections:
  - name: cluster-a
    encryption:
      enabled: true
      namespaceBinding: "off"
      default:
        uri: awskms://alias/primary
        duration: 24h
      overrides:
        tenant-a:
          uri: vault://alias/typo
          duration: 24h
`)

	cfg, err := LoadConfig[S2SProxyConfig](path)
	require.NoError(t, err)

	requireErrors(t, cfg.Validate(), validation.Errors{
		{
			Subject: "clusterConnections[0].encryption.overrides[tenant-a]",
			Field:   "uri",
			Message: invalidURI("vault://alias/typo"),
		},
	})
}

func TestMuxPoolConfigValidation(t *testing.T) {
	tests := []struct {
		name   string
		remote ClusterDefinition
		want   validation.Errors
	}{
		{
			name: "valid client pools",
			remote: ClusterDefinition{
				ConnectionType: ConnTypeMuxClient,
				MuxPools:       &MuxPoolConfig{GeneralCount: 1, ReplicationCount: 9},
			},
		},
		{
			name: "valid server pools",
			remote: ClusterDefinition{
				ConnectionType: ConnTypeMuxServer,
				MuxPools:       &MuxPoolConfig{GeneralCount: 2, ReplicationCount: 8},
			},
		},
		{
			name:   "legacy count remains valid",
			remote: ClusterDefinition{ConnectionType: ConnTypeMuxClient, MuxCount: 10},
		},
		{
			name:   "negative legacy count is rejected",
			remote: ClusterDefinition{ConnectionType: ConnTypeMuxClient, MuxCount: -1},
			want: validation.Errors{
				{Subject: "clusterConnections[0].remote", Field: "muxCount", Message: "not greater than or equal to 0"},
			},
		},
		{
			name: "both counts are required",
			remote: ClusterDefinition{
				ConnectionType: ConnTypeMuxClient,
				MuxPools:       &MuxPoolConfig{},
			},
			want: validation.Errors{
				{Subject: "clusterConnections[0].remote.muxPools", Field: "generalCount", Message: "not greater than or equal to 1"},
				{Subject: "clusterConnections[0].remote.muxPools", Field: "replicationCount", Message: "not greater than or equal to 1"},
			},
		},
		{
			name: "negative counts are rejected",
			remote: ClusterDefinition{
				ConnectionType: ConnTypeMuxClient,
				MuxPools:       &MuxPoolConfig{GeneralCount: -1, ReplicationCount: -2},
			},
			want: validation.Errors{
				{Subject: "clusterConnections[0].remote.muxPools", Field: "generalCount", Message: "not greater than or equal to 1"},
				{Subject: "clusterConnections[0].remote.muxPools", Field: "replicationCount", Message: "not greater than or equal to 1"},
			},
		},
		{
			name: "legacy and explicit counts conflict",
			remote: ClusterDefinition{
				ConnectionType: ConnTypeMuxClient,
				MuxCount:       10,
				MuxPools:       &MuxPoolConfig{GeneralCount: 1, ReplicationCount: 9},
			},
			want: validation.Errors{
				{Subject: "clusterConnections[0].remote", Field: "muxCount", Message: "cannot be set together with muxPools"},
			},
		},
		{
			name: "pools require a mux transport",
			remote: ClusterDefinition{
				ConnectionType: ConnTypeTCP,
				MuxPools:       &MuxPoolConfig{GeneralCount: 1, ReplicationCount: 1},
			},
			want: validation.Errors{
				{Subject: "clusterConnections[0].remote", Field: "muxPools", Message: "is only supported for mux-client and mux-server connections"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := S2SProxyConfig{ClusterConnections: []ClusterConnConfig{{Remote: tt.remote}}}
			err := cfg.Validate()
			if tt.want == nil {
				require.NoError(t, err)
				return
			}
			requireErrors(t, err, tt.want)
		})
	}
}

func TestLoadExplicitMuxPools(t *testing.T) {
	path := writeYAML(t, `
clusterConnections:
  - name: cluster-a
    remote:
      connectionType: mux-client
      muxPools:
        generalCount: 2
        replicationCount: 8
`)

	cfg, err := LoadConfig[S2SProxyConfig](path)
	require.NoError(t, err)
	require.NoError(t, cfg.Validate())
	require.Equal(t, &MuxPoolConfig{GeneralCount: 2, ReplicationCount: 8}, cfg.ClusterConnections[0].Remote.MuxPools)
	require.Equal(t, 10, cfg.ClusterConnections[0].Remote.MuxPools.Total())
}
