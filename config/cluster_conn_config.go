package config

import (
	"errors"
	"fmt"

	"go.temporal.io/proxy/pkg/validation"

	"github.com/temporalio/s2s-proxy/collect"
	"github.com/temporalio/s2s-proxy/encryption"
)

// Looking for examples? Check ./develop/sample-cluster-conn-config.yaml
type (
	ClusterConnConfig struct {
		Name                         string              `yaml:"name"`
		Local                        ClusterDefinition   `yaml:"local"`
		Remote                       ClusterDefinition   `yaml:"remote"`
		ReplicationEndpoint          string              `yaml:"replicationEndpoint"`
		FVITranslation               IntMapping          `yaml:"failoverVersionIncrementTranslation"`
		ACLPolicy                    *ACLPolicy          `yaml:"aclPolicy"`
		NamespaceTranslation         StringTranslator    `yaml:"namespaceTranslation"`
		SearchAttributeTranslation   SATranslationConfig `yaml:"searchAttributeTranslation"`
		CustomSearchAttributeAliases CustomSAAliasConfig `yaml:"customSearchAttributeAliases"`
		RemoteClusterHealthCheck     HealthCheckConfig   `yaml:"remoteClusterHealthCheck"`
		LocalClusterHealthCheck      HealthCheckConfig   `yaml:"localClusterHealthCheck"`
		ShardCountConfig             ShardCountConfig    `yaml:"shardCount"`
		MemberlistConfig             *MemberlistConfig   `yaml:"memberlist"`
		EncryptionConfig             EncryptionConfig    `yaml:"encryption"`
	}

	StringTranslator struct {
		Mappings    []StringMapping `yaml:"mappings"`
		cachedBiMap collect.StaticBiMap[string, string]
	}

	StringMapping struct {
		Local  string `yaml:"local"`
		Remote string `yaml:"remote"`
	}

	IntMapping struct {
		Local  int64 `yaml:"local"`
		Remote int64 `yaml:"remote"`
	}

	ConnectionType string

	ClusterDefinition struct {
		ConnectionType ConnectionType `yaml:"connectionType"`
		TcpClient      TCPTLSInfo     `yaml:"tcpClient"`
		TcpServer      TCPTLSInfo     `yaml:"tcpServer"`
		MuxCount       int            `yaml:"muxCount"`
		MuxPools       *MuxPoolConfig `yaml:"muxPools,omitempty"`
		MuxAddressInfo TCPTLSInfo     `yaml:"muxAddressInfo"`
		// Credentials controls which identity calls on this connection present to the cluster.
		// Only the local cluster definition supports it.
		Credentials *CredentialsConfig `yaml:"credentials"`
		// Keepalive configures HTTP/2 keepalive on the gRPC client and server built from this definition.
		Keepalive *KeepaliveConfig `yaml:"keepalive"`
	}

	// MuxPoolConfig reserves independent physical mux sessions for general and
	// replication traffic. Both pools are required when the block is present.
	MuxPoolConfig struct {
		GeneralCount     int `yaml:"generalCount"`
		ReplicationCount int `yaml:"replicationCount"`
	}

	CredentialsConfig struct {
		// Identity is whose credentials the cluster sees. Empty means CredentialIdentityDefault.
		Identity CredentialIdentity `yaml:"identity"`
	}

	// CredentialIdentity is whose credentials a cluster sees on calls from the proxy. The credential headers are
	// "authorization" and "authorization-extras".
	CredentialIdentity string

	TCPTLSInfo struct {
		ConnectionString string               `yaml:"address"`
		TLSConfig        encryption.TLSConfig `yaml:"tls"`
	}

	ShardCountConfig struct {
		Mode             ShardCountMode `yaml:"mode"`
		LocalShardCount  int32          `yaml:"localShardCount"`
		RemoteShardCount int32          `yaml:"remoteShardCount"`
	}
)

const (
	// CredentialIdentityDefault forwards the caller's credentials: whatever the caller sent is passed through
	// unchanged, and the proxy adds none. It applies when identity is not set.
	CredentialIdentityDefault CredentialIdentity = "default"
	// CredentialIdentityProxy drops forwarded credentials and sends the auth.CredentialProvider's instead.
	CredentialIdentityProxy CredentialIdentity = "proxy"
	// CredentialIdentityStrip drops forwarded credentials and sends none.
	CredentialIdentityStrip CredentialIdentity = "strip"
)

const (
	ConnTypeTCP       ConnectionType = "tcp"
	ConnTypeMuxServer ConnectionType = "mux-server"
	ConnTypeMuxClient ConnectionType = "mux-client"
)

func (config *StringTranslator) AsLocalToRemoteBiMap() (collect.StaticBiMap[string, string], error) {
	if config.cachedBiMap != nil {
		return config.cachedBiMap, nil
	}
	mapping, err := collect.NewStaticBiMap(func(yield func(string, string) bool) {
		for _, mapping := range config.Mappings {
			if !yield(mapping.Local, mapping.Remote) {
				return
			}
		}
	}, len(config.Mappings))
	if err != nil {
		return nil, err
	}
	config.cachedBiMap = mapping
	return config.cachedBiMap, nil
}

// CredentialIdentity returns whose credentials this cluster sees, defaulting to CredentialIdentityDefault.
func (c ClusterDefinition) CredentialIdentity() CredentialIdentity {
	if c.Credentials == nil || c.Credentials.Identity == "" {
		return CredentialIdentityDefault
	}
	return c.Credentials.Identity
}

// Validate reports problems in this connection's transport, encryption,
// credentials, and keepalive configuration.
func (c *ClusterConnConfig) Validate() error {
	return validation.Validate(
		"",
		validation.Nested("local", &c.Local),
		validation.Nested("remote", &c.Remote),
		validation.Nested("encryption", &c.EncryptionConfig),
		validation.Nested("local.keepalive", c.Local.Keepalive),
		validation.Nested("remote.keepalive", c.Remote.Keepalive),
		validation.Field("local.credentials.identity", c.Local, func(local ClusterDefinition) error {
			switch identity := local.CredentialIdentity(); identity {
			case CredentialIdentityDefault, CredentialIdentityStrip:
				return nil
			case CredentialIdentityProxy:
				if local.ConnectionType != ConnTypeTCP {
					return fmt.Errorf("identity %q requires connectionType %q, got %q",
						identity, ConnTypeTCP, local.ConnectionType)
				}
				return nil
			default:
				return fmt.Errorf("unsupported identity %q: must be %q, %q or %q",
					identity, CredentialIdentityDefault, CredentialIdentityProxy, CredentialIdentityStrip)
			}
		}),
		validation.Field("remote.credentials", c.Remote.Credentials, func(credentials *CredentialsConfig) error {
			if credentials != nil {
				return errors.New("credentials are only supported on the local cluster definition")
			}
			return nil
		}),
	)
}

func (c *ClusterDefinition) Validate() error {
	rules := []validation.Rule{
		validation.WhenNested(func() bool { return c.MuxPools != nil }, "muxPools", c.MuxPools),
		validation.Field("muxCount", c.MuxCount, validation.GTE(0)),
	}
	if c.MuxPools != nil && c.ConnectionType != ConnTypeMuxClient && c.ConnectionType != ConnTypeMuxServer {
		rules = append(rules, validation.Field("muxPools", c.MuxPools, func(*MuxPoolConfig) error {
			return errors.New("is only supported for mux-client and mux-server connections")
		}))
	}
	if c.MuxPools != nil && c.MuxCount != 0 {
		rules = append(rules, validation.Field("muxCount", c.MuxCount, func(int) error {
			return errors.New("cannot be set together with muxPools")
		}))
	}
	return validation.Validate("", rules...)
}

func (c *MuxPoolConfig) Validate() error {
	return validation.Validate(
		"",
		validation.Field("generalCount", c.GeneralCount, validation.GTE(1)),
		validation.Field("replicationCount", c.ReplicationCount, validation.GTE(1)),
	)
}

func (c MuxPoolConfig) Total() int {
	return c.GeneralCount + c.ReplicationCount
}

// EffectiveMuxPools resolves explicit pool sizes and legacy muxCount values.
// Validation must run before this method when values come from operator input.
func (c ClusterDefinition) EffectiveMuxPools() MuxPoolConfig {
	if c.MuxPools != nil {
		return *c.MuxPools
	}
	total := c.MuxCount
	if total == 0 {
		total = 10
	}
	if total < 2 {
		total = 2
	}
	return MuxPoolConfig{GeneralCount: 1, ReplicationCount: total - 1}
}
