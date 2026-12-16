package config

import (
	"errors"
	"fmt"

	"go.temporal.io/proxy/pkg/validation"
	"go.temporal.io/server/common/primitives"

	"github.com/temporalio/s2s-proxy/collect"
	"github.com/temporalio/s2s-proxy/encryption"
)

// Looking for examples? Check ./develop/sample-cluster-conn-config.yaml
type (
	ClusterConnConfig struct {
		Name                            string                          `yaml:"name"`
		Local                           ClusterDefinition               `yaml:"local"`
		Remote                          ClusterDefinition               `yaml:"remote"`
		ReplicationEndpoint             string                          `yaml:"replicationEndpoint"`
		NamespaceFailoverVersionRewrite NamespaceFailoverVersionRewrite `yaml:"namespaceFailoverVersionRewrite"`
		FVITranslation                  IntMapping                      `yaml:"failoverVersionIncrementTranslation"`
		ACLPolicy                       *ACLPolicy                      `yaml:"aclPolicy"`
		NamespaceTranslation            StringTranslator                `yaml:"namespaceTranslation"`
		SearchAttributeTranslation      SATranslationConfig             `yaml:"searchAttributeTranslation"`
		CustomSearchAttributeAliases    CustomSAAliasConfig             `yaml:"customSearchAttributeAliases"`
		RemoteClusterHealthCheck        HealthCheckConfig               `yaml:"remoteClusterHealthCheck"`
		LocalClusterHealthCheck         HealthCheckConfig               `yaml:"localClusterHealthCheck"`
		ShardCountConfig                ShardCountConfig                `yaml:"shardCount"`
		MemberlistConfig                *MemberlistConfig               `yaml:"memberlist"`
		EncryptionConfig                EncryptionConfig                `yaml:"encryption"`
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
		MuxAddressInfo TCPTLSInfo     `yaml:"muxAddressInfo"`
		// Credentials controls which identity calls on this connection present to the cluster.
		// Only the local cluster definition supports it.
		Credentials *CredentialsConfig `yaml:"credentials"`
		// Keepalive configures HTTP/2 keepalive on the gRPC client and server built from this definition.
		Keepalive *KeepaliveConfig `yaml:"keepalive"`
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

// Validate reports problems in this connection's encryption, namespace
// translation, credentials, and keepalive configuration.
func (c *ClusterConnConfig) Validate() error {
	return validation.Validate(
		"",
		validation.Nested("encryption", &c.EncryptionConfig),
		validation.Nested("local.keepalive", c.Local.Keepalive),
		validation.Nested("remote.keepalive", c.Remote.Keepalive),
		validation.Field("namespaceTranslation.mappings", c.NamespaceTranslation.Mappings, func(mappings []StringMapping) error {
			for _, mapping := range mappings {
				if (mapping.Local == primitives.SystemLocalNamespace) != (mapping.Remote == primitives.SystemLocalNamespace) {
					return fmt.Errorf("cannot translate namespace %q to or from a different namespace", primitives.SystemLocalNamespace)
				}
			}
			return nil
		}),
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
