package config

// NamespaceFailoverVersionRewrite lets a namespace hand over between clusters
// that use different failover version increments. When enabled, the proxy maps
// namespace failover versions in namespace metadata to versions the receiving
// cluster owns, and rejects versions the receiving cluster would misread. Both
// clusters' failover version settings are read from DescribeCluster.
type NamespaceFailoverVersionRewrite struct {
	Enabled bool `yaml:"enabled"`
}
