package proxy

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"time"

	grpcprom "github.com/grpc-ecosystem/go-grpc-middleware/providers/prometheus"
	"github.com/prometheus/client_golang/prometheus"
	"go.temporal.io/api/operatorservice/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/server/api/adminservice/v1"
	"go.temporal.io/server/common/log"
	"go.temporal.io/server/common/log/tag"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/temporalio/s2s-proxy/auth"
	"github.com/temporalio/s2s-proxy/collect"
	"github.com/temporalio/s2s-proxy/common"
	"github.com/temporalio/s2s-proxy/config"
	"github.com/temporalio/s2s-proxy/encryption"
	"github.com/temporalio/s2s-proxy/encryption/extension"
	"github.com/temporalio/s2s-proxy/encryption/vault"
	"github.com/temporalio/s2s-proxy/interceptor"
	"github.com/temporalio/s2s-proxy/logging"
	"github.com/temporalio/s2s-proxy/metrics"
	"github.com/temporalio/s2s-proxy/transport/grpcutil"
	"github.com/temporalio/s2s-proxy/transport/mux"
)

const (
	LogStreamObserver    = "streamObserver"
	LogMuxManager        = "muxManager"
	LogTCPServer         = "tcpServer"
	LogClusterConnection = "clusterConnection"
	LogInterceptor       = "interceptor"
	LogTLSHandshake      = "tlsHandshake"
)

type (
	// simpleGRPCServer is a self-sufficient package of listener, server, logger, and lifetime. It can be Started,
	// which creates a GoRoutine that listens on the provided listener using server.Serve until lifetime closes.
	simpleGRPCServer struct {
		name     string
		lifetime context.Context
		listener net.Listener
		server   *grpc.Server
		logger   log.Logger
	}

	// describableClientConn is a small extension to add a Describe() method to grpc.ClientConn. Used for logging.
	describableClientConn struct {
		*grpc.ClientConn
	}

	// ClusterConnection contains a bidirectional connection between a local Temporal server and a remote.
	ClusterConnection struct {
		// When lifetime closes, all clients and servers in ClusterConnection will stop.
		lifetime context.Context
		// outboundServer receives connections from the local Temporal and makes calls using outboundClient.
		outboundServer contextAwareServer
		// outboundClient is connected to a remote Temporal server somewhere.
		outboundClient upstream
		// inboundServer receives connections from a remote Temporal server and calls using the inboundClient.
		inboundServer contextAwareServer
		// inboundClient talks to the local Temporal frontend.
		inboundClient    upstream
		inboundObserver  *ReplicationStreamObserver
		outboundObserver *ReplicationStreamObserver
		shardManager     ShardManager
		loggers          logging.LoggerProvider
	}
	// upstream is a conn the proxy forwards calls on, together with the
	// encryptors for the side it faces. Encryptors belong to the conn, not to the
	// server using it: in routing mode a server opens replication streams on its
	// managedClient, which faces the other way. conn is deliberately not embedded,
	// so calls can't reach it without going through adminConn or payloadConn.
	upstream struct {
		conn       closableClientConn
		encryptors connEncryptors
	}
	// connEncryptors are the encryptors for one client conn, built for the side
	// the conn faces: peer-facing seals requests and opens responses,
	// local-facing does the reverse. The zero value encrypts nothing.
	connEncryptors struct {
		payload *interceptor.Encryptor
		admin   *interceptor.AdminEncryptor
	}
	// contextAwareServer represents a startable gRPC server used to provide the Temporal interface on some connection.
	// IsUsable and Describe allow the caller to know and log the current state of the server.
	contextAwareServer interface {
		Start()
		Describe() string
		Name() string
		CanAcceptConnections() bool
	}
	// closableClientConn represents a ClientConnInterface with a Close and a Describe. It's implemented by
	// grpcutil.MultiClientConn and describableClientConn.
	closableClientConn interface {
		grpc.ClientConnInterface
		Close() error
		Describe() string
		CanMakeCalls() bool
	}
	serverConfiguration struct {
		// name identifies the connection in metrics and in the mux custom resolver. Must be sanitized.
		name string
		// clusterDefinition contains the connection information for the server
		clusterDefinition config.ClusterDefinition
		// directionLabel is used in metrics. DO NOT hang application logic off of this! Pass the appropriate arguments instead.
		directionLabel string
		// client is the upstream that the server will use to make calls.
		client upstream
		// managedClient is updated by the multi-mux-manager that also owns the server. Needs some more cleanup.
		managedClient upstream
		// callerNamesLocalNamespaces says whether the caller on this side addresses
		// namespaces by their local name. The outbound server is called by the local
		// cluster, so it does; the inbound server is called by the peer, so it does
		// not and needs nsTranslations applied first. See stampAndTranslate.
		callerNamesLocalNamespaces bool
		// nsTranslations and saTranslations are used to translate namespace and search attribute names.
		nsTranslations   collect.StaticBiMap[string, string]
		saTranslations   config.SearchAttributeTranslation
		overrides        AdminServiceOverrides
		aclPolicy        *config.ACLPolicy
		shardCountConfig config.ShardCountConfig
		loggers          logging.LoggerProvider

		shardManager      ShardManager
		lcmParameters     LCMParameters
		routingParameters RoutingParameters
	}
)

func sanitizeConnectionName(name string) string {
	// Prometheus is more restrictive than grpc.Dial, so we'll just reuse the prometheus sanitizer for now
	return metrics.SanitizeForPrometheus(name)
}

// NewClusterConnection unpacks the connConfig and creates the inbound and outbound clients and servers.
// extensions are the dialed extension servers that connConfig's encryption key URIs may name; nil is fine
// when they name none.
func NewClusterConnection(
	lifetime context.Context,
	connConfig config.ClusterConnConfig,
	extensions extension.Connections,
	logProvider logging.LoggerProvider,
) (*ClusterConnection, error) {
	return newClusterConnection(lifetime, connConfig, extensions, logProvider, auth.EmptyCredentialProvider{})
}

// newClusterConnection is NewClusterConnection with a CredentialProvider. Its credentials are attached to calls made to
// the local Temporal server when local.credentials.identity is "proxy", and never to the remote side.
func newClusterConnection(
	lifetime context.Context,
	connConfig config.ClusterConnConfig,
	extensions extension.Connections,
	logProvider logging.LoggerProvider,
	credentialProvider auth.CredentialProvider,
) (*ClusterConnection, error) {
	// The name is used in metrics and in the protocol for identifying the multi-client-conn. Sanitize it or else grpc.Dial will be very unhappy.
	sanitizedConnectionName := sanitizeConnectionName(connConfig.Name)
	cc := &ClusterConnection{
		lifetime: lifetime,
		loggers:  logProvider.With(tag.NewStringTag("clusterConn", sanitizedConnectionName)),
	}
	var err error
	cc.inboundClient.conn, err = createClient(lifetime, sanitizedConnectionName, connConfig.Local, "inbound", credentialProvider)
	if err != nil {
		return nil, err
	}
	cc.outboundClient.conn, err = createClient(lifetime, sanitizedConnectionName, connConfig.Remote, "outbound", auth.EmptyCredentialProvider{})
	if err != nil {
		return nil, err
	}
	nsTranslations, err := connConfig.NamespaceTranslation.AsLocalToRemoteBiMap()
	if err != nil {
		return nil, err
	}
	saTranslations, err := connConfig.SearchAttributeTranslation.AsLocalToRemoteSATranslation()
	if err != nil {
		return nil, err
	}

	cc.outboundClient.encryptors, cc.inboundClient.encryptors, err = newEncryptors(lifetime, connConfig.EncryptionConfig,
		nsTranslations, cc.inboundClient.conn, cc.outboundClient.conn, connConfig.Local.CredentialIdentity(), extensions, cc.loggers.Get(LogClusterConnection))
	if err != nil {
		return nil, err
	}

	cc.shardManager = NewShardManager(connConfig.MemberlistConfig, connConfig.ShardCountConfig, connConfig.Local.TcpClient.TLSConfig, logProvider)

	getLCMParameters := func(shardCountConfig config.ShardCountConfig, inverse bool) LCMParameters {
		if shardCountConfig.Mode != config.ShardCountLCM {
			return LCMParameters{}
		}
		lcm := common.LCM(shardCountConfig.LocalShardCount, shardCountConfig.RemoteShardCount)
		if inverse {
			return LCMParameters{
				LCM:              lcm,
				TargetShardCount: shardCountConfig.LocalShardCount,
			}
		}
		return LCMParameters{
			LCM:              lcm,
			TargetShardCount: shardCountConfig.RemoteShardCount,
		}
	}
	getRoutingParameters := func(shardCountConfig config.ShardCountConfig, inverse bool, directionLabel string) RoutingParameters {
		if shardCountConfig.Mode != config.ShardCountRouting {
			return RoutingParameters{}
		}
		if inverse {
			return RoutingParameters{
				OverrideShardCount:     shardCountConfig.RemoteShardCount,
				RoutingLocalShardCount: shardCountConfig.LocalShardCount,
				DirectionLabel:         directionLabel,
			}
		}
		return RoutingParameters{
			OverrideShardCount:     shardCountConfig.LocalShardCount,
			RoutingLocalShardCount: shardCountConfig.RemoteShardCount,
			DirectionLabel:         directionLabel,
		}
	}

	localExportModes, remoteExportModes := connConfig.NamespaceExportModeOverrides.ReceiverModes()
	var localDefault, remoteDefault *[2]*string
	if modes := connConfig.DefaultNamespaceExportModes; modes != nil {
		localDefault = &[2]*string{modes["local"], modes["remote"]}
		remoteDefault = &[2]*string{modes["remote"], modes["local"]}
	}
	inboundCfg := serverConfiguration{
		name:              sanitizedConnectionName,
		clusterDefinition: connConfig.Remote,
		directionLabel:    "inbound",
		client:            cc.inboundClient,
		managedClient:     cc.outboundClient,
		// The peer calls us, so it names namespaces the way the peer knows them.
		callerNamesLocalNamespaces: false,
		nsTranslations:             nsTranslations.Inverse(),
		saTranslations:             saTranslations.Inverse(),
		overrides: AdminServiceOverrides{
			FVI:                             connConfig.FVITranslation.Local,
			RewriteNamespaceFailoverVersion: connConfig.NamespaceFailoverVersionRewrite.Enabled,
			ReplicationEndpoint:             connConfig.ReplicationEndpoint,
			CustomSearchAttributeAliases:    connConfig.CustomSearchAttributeAliases,
			DefaultNamespaceExportModes:     remoteDefault,
			NamespaceExportModes:            remoteExportModes,
			ReverseNamespaceExportModes:     localExportModes,
		},
		// TODO: There is no test checking that ACLPolicy isn't accidentally dropped
		aclPolicy:         connConfig.ACLPolicy,
		shardCountConfig:  connConfig.ShardCountConfig,
		loggers:           cc.loggers,
		shardManager:      cc.shardManager,
		lcmParameters:     getLCMParameters(connConfig.ShardCountConfig, true),
		routingParameters: getRoutingParameters(connConfig.ShardCountConfig, true, "inbound"),
	}
	cc.inboundServer, cc.inboundObserver, err = createServer(lifetime, inboundCfg)
	if err != nil {
		return nil, fmt.Errorf("failed to create inbound server: %w\nConfig:%+v", err, inboundCfg)
	}

	outboundCfg := serverConfiguration{
		name:              sanitizedConnectionName,
		clusterDefinition: connConfig.Local,
		directionLabel:    "outbound",
		client:            cc.outboundClient,
		managedClient:     cc.inboundClient,
		// The local cluster calls us, so it already names local namespaces.
		callerNamesLocalNamespaces: true,
		nsTranslations:             nsTranslations,
		saTranslations:             saTranslations,
		overrides: AdminServiceOverrides{
			FVI:                             connConfig.FVITranslation.Remote,
			RewriteNamespaceFailoverVersion: connConfig.NamespaceFailoverVersionRewrite.Enabled,
			DefaultNamespaceExportModes:     localDefault,
			NamespaceExportModes:            localExportModes,
			ReverseNamespaceExportModes:     remoteExportModes,
			ExportModeRemoteToLocal:         nsTranslations.Inverse(),
		},
		shardCountConfig:  connConfig.ShardCountConfig,
		loggers:           cc.loggers,
		shardManager:      cc.shardManager,
		lcmParameters:     getLCMParameters(connConfig.ShardCountConfig, false),
		routingParameters: getRoutingParameters(connConfig.ShardCountConfig, false, "outbound"),
	}
	cc.outboundServer, cc.outboundObserver, err = createServer(lifetime, outboundCfg)
	if err != nil {
		return nil, fmt.Errorf("failed to create outbound server: %w\nConfig:%v", err, outboundCfg)
	}

	return cc, nil
}

// runKindsCacheSize bounds how many runs' kinds a connection remembers.
const runKindsCacheSize = 10000

// newAdminEncryptor builds the admin encryptors. It is a variable so tests can
// see the config newEncryptors assembles.
var newAdminEncryptor = interceptor.NewAdminEncryptor

// newEncryptors builds the encryptors for each side of a connection, a payload
// and an admin encryptor apiece, or zero values when cfg names no keys. All of
// them share one vault, which holds KEKs until lifetime ends.
//
// The two sides are mirror images, so the peer only ever sees sealed payloads
// and the local cluster only ever sees opened ones. Outbound seals what the
// local cluster sends and opens what the peer returns; inbound opens what the
// peer sends and seals what the local cluster returns.
//
// Workflow and operator payloads are bound to the namespace's name on the peer,
// nsTranslations' remote side, or the local name when it has no mapping. Both
// sides see the local name on the context, so both agree, and so does a
// temporal-proxy in front of the peer that translates the same way.
//
// Admin payloads are bound the same way, by the namespace of the replication
// task carrying them. Tasks name it by ID, which the local cluster, reached
// through local, resolves to a name. That only happens when cfg binds at all:
// under "off" nothing is bound and admin payloads keep the replication key's
// name. An ID that fails to resolve falls back to that name too, except under
// "strict", where the fallback would be refused when read back, so the payload
// fails instead.
//
// cfg.Enabled only decides whether either side seals. As long as cfg names keys
// both sides open, so switching encryption off does not strand what was sealed
// while it was on.
func newEncryptors(
	lifetime context.Context,
	cfg config.EncryptionConfig,
	nsTranslations collect.StaticBiMap[string, string],
	local, remote grpc.ClientConnInterface,
	identity config.CredentialIdentity,
	extensions extension.Connections,
	logger log.Logger,
) (outbound, inbound connEncryptors, err error) {
	if cfg.Default == nil {
		return connEncryptors{}, connEncryptors{}, nil
	}

	v, err := vault.New(lifetime, vault.Config{Logger: logger, Encryption: cfg, Extensions: extensions})
	if err != nil {
		return connEncryptors{}, connEncryptors{}, fmt.Errorf("failed to create vault: %w", err)
	}

	if cfg.Enabled && cfg.AllowOpaquePlaintext {
		logger.Warn("encryption.allowOpaquePlaintext is set: HSM and CHASM state cross to the peer unsealed")
	}

	observer := newOpaqueObserver(logger)
	label := func(ns string) string {
		if remote, ok := nsTranslations.GetExists(ns); ok {
			return remote
		}

		return ns
	}
	binding := vault.NewBindingMeter()

	// Classifying runs needs names even when nothing is bound, so names always
	// exists; the binder only gets it when binding is on. With system
	// workflows on, runs are classified whether or not this side seals,
	// because opening a system run's outer payload visits the customer
	// payloads nested in it.
	localClient := workflowservice.NewWorkflowServiceClient(local)
	runNames := newNamespaceNames(localClient)
	var names interceptor.NamespaceResolver
	if cfg.NamespaceBinding != config.NamespaceBindingOff {
		names = runNames
	}
	runObserver := newRunObserver(logger)
	var runs interceptor.RunClassifier
	if cfg.SystemWorkflows {
		// Use the underlying peer connection: opening the raw-history response
		// here would invoke the classifier that's waiting for it.
		sender := adminservice.NewAdminServiceClient(remote)
		kinds := newRunKinds(runNames, adminservice.NewAdminServiceClient(local), sender, runKindsCacheSize, runObserver)
		// Only the proxy's own credentials, or none, can be checked now: by
		// default the lookups carry the caller's, and there is no caller yet.
		if identity != config.CredentialIdentityDefault {
			if err := kinds.check(lifetime, logger); err != nil {
				return connEncryptors{}, connEncryptors{}, errors.Join(err, v.Close())
			}
		}
		runs = kinds
	}

	side := func(reverse bool) (connEncryptors, error) {
		ec := interceptor.EncryptorConfig{
			Enabled:                cfg.Enabled,
			Vault:                  v,
			Reverse:                reverse,
			AlreadySealedEncodings: cfg.AlreadySealedEncodings,
			EncodeFailures:         cfg.Failures,
			Label:                  label,
			Binding:                binding,
		}

		payload, err := interceptor.NewEncryptor(ec)
		if err != nil {
			return connEncryptors{}, err
		}

		admin, err := newAdminEncryptor(interceptor.AdminEncryptorConfig{
			EncryptorConfig:      ec,
			AllowOpaquePlaintext: cfg.AllowOpaquePlaintext,
			Observer:             observer,
			Namespaces:           names,
			Runs:                 runs,
			RunObserver:          runObserver,
			StrictNamespaces:     cfg.NamespaceBinding == config.NamespaceBindingStrict,
			NamespaceObserver:    newNamespaceObserver(logger),
			VisitErrors:          newVisitErrorObserver(logger),
		})
		if err != nil {
			return connEncryptors{}, err
		}

		return connEncryptors{payload: payload, admin: admin}, nil
	}

	if outbound, err = side(false); err != nil {
		return connEncryptors{}, connEncryptors{}, errors.Join(err, v.Close())
	}

	if inbound, err = side(true); err != nil {
		return connEncryptors{}, connEncryptors{}, errors.Join(err, v.Close())
	}

	context.AfterFunc(lifetime, func() { _ = v.Close() })
	return outbound, inbound, nil
}

// adminConn returns u's conn behind its admin encryptor, for the admin clients.
func (u upstream) adminConn() grpc.ClientConnInterface { return u.encryptors.adminConn(u.conn) }

// payloadConn returns u's conn behind its payload encryptor, for the workflow
// and operator clients.
func (u upstream) payloadConn() grpc.ClientConnInterface { return u.encryptors.payloadConn(u.conn) }

// payloadConn returns conn with e's payload encryptor in front of it, for the
// workflow and operator clients.
func (e connEncryptors) payloadConn(conn grpc.ClientConnInterface) grpc.ClientConnInterface {
	if e.payload == nil {
		return conn
	}

	return interceptedClientConn{ClientConnInterface: conn, intercept: e.payload.UnaryClientInterceptor}
}

// adminConn returns conn with e's admin encryptor in front of its unary calls
// and its streams, for the admin clients.
func (e connEncryptors) adminConn(conn grpc.ClientConnInterface) grpc.ClientConnInterface {
	if e.admin == nil {
		return conn
	}

	return interceptedClientConn{ClientConnInterface: conn, intercept: e.admin.Unary, interceptStream: e.admin.Stream}
}

func createClient(
	lifetime context.Context,
	connectionName string,
	transportCfg config.ClusterDefinition,
	directionLabel string,
	credentialProvider auth.CredentialProvider,
) (closableClientConn, error) {
	var clientOptions grpcutil.ClientOptions
	switch identity := transportCfg.CredentialIdentity(); identity {
	case config.CredentialIdentityDefault:
		// Forward the caller's credentials.
	case config.CredentialIdentityStrip:
		clientOptions.StripOutgoingMetadataKeys = auth.CredentialHeaders
	case config.CredentialIdentityProxy:
		if auth.IsEmptyCredentialProvider(credentialProvider) {
			return nil, fmt.Errorf("%s client: credentials identity %q but no CredentialProvider is configured", directionLabel, identity)
		}
		clientOptions.StripOutgoingMetadataKeys = auth.CredentialHeaders
		clientOptions.PerRPCCredentials = credentialProvider.Get()
		if clientOptions.PerRPCCredentials == nil {
			return nil, fmt.Errorf("%s client: credential provider returned no credentials", directionLabel)
		}
		if transportCfg.ConnectionType != config.ConnTypeTCP {
			return nil, fmt.Errorf("%s client: credentials require a tcp connection, got %q", directionLabel, transportCfg.ConnectionType)
		}
		if clientOptions.PerRPCCredentials.RequireTransportSecurity() && !transportCfg.TcpClient.TLSConfig.IsEnabled() {
			return nil, fmt.Errorf("%s client: credentials require TLS, but tcpClient.tls is not configured", directionLabel)
		}
	default:
		return nil, fmt.Errorf("%s client: unsupported credentials identity %q", directionLabel, identity)
	}
	if ka := transportCfg.ClientKeepalive(); ka != nil {
		params := ka.Parameters()
		clientOptions.Keepalive = &params
	}

	switch transportCfg.ConnectionType {
	case config.ConnTypeTCP:
		return buildTLSTCPClient(lifetime, transportCfg.TcpClient.ConnectionString, transportCfg.TcpClient.TLSConfig, directionLabel, clientOptions)
	case config.ConnTypeMuxClient, config.ConnTypeMuxServer:
		return grpcutil.NewMultiClientConn(lifetime, fmt.Sprintf("client-conn-%s", connectionName),
			// TLS is handled by the mux connection, so tlsConfig will always be nil
			grpcutil.MakeDialOptions(nil, metrics.GetGRPCClientMetrics(directionLabel), clientOptions)...)
	default:
		return nil, errors.New("invalid connection type")
	}
}

func createServer(lifetime context.Context, c serverConfiguration) (contextAwareServer, *ReplicationStreamObserver, error) {
	switch c.clusterDefinition.ConnectionType {
	case config.ConnTypeTCP:
		// No special logic required for managedClient
		return createTCPServer(lifetime, c)
	case config.ConnTypeMuxClient, config.ConnTypeMuxServer:
		observer := NewReplicationStreamObserver(c.loggers.Get(LogStreamObserver))
		grpcServer, err := buildProxyServer(c, encryption.TLSConfig{}, observer.ReportStreamValue, lifetime)
		if err != nil {
			return nil, nil, err
		}
		// The Mux manager needs to update its associated client
		muxMgr, err := mux.NewGRPCMuxManager(lifetime, c.name, c.clusterDefinition,
			c.managedClient.conn.(*grpcutil.MultiClientConn), grpcServer, c.loggers.Get(LogMuxManager))
		if err != nil {
			return nil, nil, err
		}
		return muxMgr, observer, nil
	default:
		return nil, nil, errors.New("invalid connection type")
	}
}

func createTCPServer(lifetime context.Context, c serverConfiguration) (contextAwareServer, *ReplicationStreamObserver, error) {
	observer := NewReplicationStreamObserver(c.loggers.Get(LogStreamObserver))
	listener, err := net.Listen("tcp", c.clusterDefinition.TcpServer.ConnectionString)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid configuration for inbound server: %w", err)
	}
	// Ending the lifetime releases the port.
	context.AfterFunc(lifetime, func() { _ = listener.Close() })
	grpcServer, err := buildProxyServer(c, c.clusterDefinition.TcpServer.TLSConfig, observer.ReportStreamValue, lifetime)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create inbound server: %w", err)
	}
	server := &simpleGRPCServer{
		name:     c.name,
		lifetime: lifetime,
		listener: listener,
		server:   grpcServer,
		logger:   log.With(c.loggers.Get(LogTCPServer), tag.NewStringTag("direction", c.directionLabel), tag.Address(listener.Addr().String())),
	}
	return server, observer, nil
}

// buildTLSTCPClient creates a grpc.ClientConn using the provided configuration. It schedules a goroutine that closes
// the grpc.ClientConn when the provided lifetime ends.
func buildTLSTCPClient(
	lifetime context.Context,
	serverAddress string,
	tlsCfg encryption.TLSConfig,
	metricLabel string,
	clientOptions grpcutil.ClientOptions,
) (closableClientConn, error) {
	var parsedTLSCfg *tls.Config
	if tlsCfg.IsEnabled() {
		var err error
		parsedTLSCfg, err = encryption.GetClientTLSConfig(tlsCfg)
		if err != nil {
			return nil, fmt.Errorf("config error when creating tls config: %w", err)
		}
	}
	client, err := grpc.NewClient(serverAddress, grpcutil.MakeDialOptions(parsedTLSCfg, metrics.GetGRPCClientMetrics(metricLabel), clientOptions)...)
	if err != nil {
		return nil, fmt.Errorf("could not create inbound client: %w", err)
	}
	context.AfterFunc(lifetime, func() {
		// grpc.ClientConn must be closed, but it's not context-aware. Make sure the client closes when the lifetime ends
		_ = client.Close()
	})
	return describableClientConn{client}, nil
}

func (c *ClusterConnection) Start() {
	if c.shardManager != nil {
		err := c.shardManager.Start(c.lifetime)
		if err != nil {
			c.loggers.Get(LogClusterConnection).Error("Failed to start shard manager", tag.Error(err))
		}
	}
	c.inboundServer.Start()
	c.inboundObserver.Start(c.lifetime, c.inboundServer.Name(), "inbound")
	c.outboundServer.Start()
	c.outboundObserver.Start(c.lifetime, c.outboundServer.Name(), "outbound")
}

func (c *ClusterConnection) Describe() string {
	return fmt.Sprintf("[ClusterConnection connects outbound server %s to outbound client %s, inbound server %s to inbound client %s]",
		c.outboundServer.Describe(), c.outboundClient.conn.Describe(), c.inboundServer.Describe(), c.inboundClient.conn.Describe())
}

func (c *ClusterConnection) AcceptingInboundTraffic() bool {
	return c.inboundClient.conn.CanMakeCalls() && c.inboundServer.CanAcceptConnections()
}

func (c *ClusterConnection) AcceptingOutboundTraffic() bool {
	return c.outboundClient.conn.CanMakeCalls() && c.outboundServer.CanAcceptConnections()
}

// buildProxyServer uses the provided serverConfiguration and TLSConfig to create a grpc.Server that proxies
// the Temporal API across the inbound ClientConnInterface.
func buildProxyServer(c serverConfiguration, tlsConfig encryption.TLSConfig, observeFn func(int32, int32), lifetime context.Context) (*grpc.Server, error) {
	serverOpts, err := makeServerOptions(c, tlsConfig)
	if err != nil {
		return nil, fmt.Errorf("could not parse server options: %w", err)
	}
	server := grpc.NewServer(serverOpts...)

	adminServiceImpl := NewAdminServiceProxyServer(
		fmt.Sprintf("%sAdminService", c.directionLabel),
		adminservice.NewAdminServiceClient(c.client.adminConn()),
		adminservice.NewAdminServiceClient(c.managedClient.adminConn()),
		c.overrides,
		[]string{c.directionLabel},
		observeFn,
		c.shardCountConfig,
		c.lcmParameters,
		c.routingParameters,
		c.loggers,
		c.shardManager,
		lifetime,
	)
	var accessControl *auth.AccessControl
	if c.aclPolicy != nil {
		accessControl = auth.NewAccesControl(c.aclPolicy.AllowedNamespaces)
	}
	workflowServiceImpl := NewWorkflowServiceProxyServer(
		fmt.Sprintf("%sWorkflowService", c.directionLabel),
		workflowservice.NewWorkflowServiceClient(c.client.payloadConn()),
		accessControl,
		c.loggers,
	)
	operatorServiceImpl := NewOperatorServiceProxyServer(
		fmt.Sprintf("%sOperatorService", c.directionLabel),
		operatorservice.NewOperatorServiceClient(c.client.payloadConn()),
		[]string{c.directionLabel},
		c.loggers,
	)
	adminservice.RegisterAdminServiceServer(server, adminServiceImpl)
	workflowservice.RegisterWorkflowServiceServer(server, workflowServiceImpl)
	operatorservice.RegisterOperatorServiceServer(server, operatorServiceImpl)
	return server, nil
}

func makeServerOptions(c serverConfiguration, tlsConfig encryption.TLSConfig) ([]grpc.ServerOption, error) {
	var unaryInterceptors []grpc.UnaryServerInterceptor
	var streamInterceptors []grpc.StreamServerInterceptor
	labelGenerator := grpcprom.WithLabelsFromContext(func(_ context.Context) (labels prometheus.Labels) {
		return prometheus.Labels{"direction": c.directionLabel}
	})

	// Ordering matters! These metrics happen BEFORE the translations/acl
	unaryInterceptors = append(unaryInterceptors, metrics.GRPCServerMetrics.UnaryServerInterceptor(labelGenerator))
	streamInterceptors = append(streamInterceptors, metrics.GRPCServerMetrics.StreamServerInterceptor(labelGenerator))

	var translators []interceptor.Translator
	if c.nsTranslations.Len() > 0 {
		translators = append(translators, interceptor.NewNamespaceNameTranslator(c.loggers.Get(LogInterceptor),
			c.nsTranslations.AsMap(), c.nsTranslations.Inverse().AsMap()))
	}

	if c.saTranslations.LenNamespaces() > 0 {
		c.loggers.Get(LogClusterConnection).Info("search attribute translation enabled", tag.NewAnyTag("mappings", c.saTranslations))
		if c.saTranslations.LenNamespaces() > 1 {
			panic("multiple namespace search attribute mappings are not supported")
		}
		translators = append(translators, interceptor.NewSearchAttributeTranslator(c.loggers.Get(LogInterceptor),
			c.saTranslations.FlattenMaps(), c.saTranslations.Inverse().FlattenMaps()))
	}

	var translate *interceptor.TranslationInterceptor
	if len(translators) > 0 {
		c.loggers.Get("init").Info("Translators enabled", tag.NewAnyTag("translators", translators))
		translate = interceptor.NewTranslationInterceptor(c.loggers.Get(LogInterceptor), translators)
		streamInterceptors = append(streamInterceptors, translate.InterceptStream)
	}

	unaryInterceptors = append(unaryInterceptors, stampAndTranslate(c.callerNamesLocalNamespaces, translate)...)

	if c.aclPolicy != nil {
		c.loggers.Get("init").Info("ACL policy enabled",
			tag.NewAnyTag("policy", c.aclPolicy),
			tag.NewStringTag("serverConfig", fmt.Sprintf("%+v", c)))
		aclInterceptor := interceptor.NewAccessControlInterceptor(c.loggers.Get(LogInterceptor),
			c.aclPolicy.AllowedMethods.AdminService, c.aclPolicy.AllowedMethods.OperatorService, c.aclPolicy.AllowedNamespaces)
		unaryInterceptors = append(unaryInterceptors, aclInterceptor.Intercept)
		streamInterceptors = append(streamInterceptors, aclInterceptor.StreamIntercept)
	}

	opts := []grpc.ServerOption{
		grpc.ChainUnaryInterceptor(unaryInterceptors...),
		grpc.ChainStreamInterceptor(streamInterceptors...),
	}
	opts = append(opts, serverKeepaliveOptions(c.clusterDefinition.ServerKeepalive())...)

	if tlsConfig.IsEnabled() {
		c.loggers.Get(LogTLSHandshake).Info("TLS is enabled", tag.NewStringTag("direction", c.directionLabel),
			tag.NewStringTag("serverConfig", fmt.Sprintf("%+v", c)))
		tlsConfig, err := encryption.GetServerTLSConfig(tlsConfig, log.With(c.loggers.Get(LogTLSHandshake),
			tag.NewStringTag("name", fmt.Sprintf("Server %s-%s", c.name, c.directionLabel))))
		if err != nil {
			return opts, err
		}
		opts = append(opts, grpc.Creds(credentials.NewTLS(tlsConfig)))
	} else {
		c.loggers.Get(LogTLSHandshake).Warn("TLS is disabled", tag.NewStringTag("direction", c.directionLabel),
			tag.NewStringTag("serverConfig", fmt.Sprintf("%+v", c)))
	}

	return opts, nil
}

// serverKeepaliveOptions returns the gRPC server options for ka. With ka nil, or its enforcement policy nil, it adds
// nothing for that part, so grpc-go's defaults apply: the server pings an idle client after 2h, and accepts at most one
// client ping every 5m, only while a stream is open.
func serverKeepaliveOptions(ka *config.ServerKeepaliveConfig) []grpc.ServerOption {
	if ka == nil {
		return nil
	}
	opts := []grpc.ServerOption{grpc.KeepaliveParams(ka.Parameters())}
	if ka.EnforcementPolicy != nil {
		opts = append(opts, grpc.KeepaliveEnforcementPolicy(ka.EnforcementPolicy.Policy()))
	}
	return opts
}

// stampAndTranslate returns [interceptor.StampNamespace] and translate in the
// order that leaves the local namespace name on the context. translate may be
// nil, which means no translation is configured and the order is moot.
//
// The stamp records whatever namespace the request names at the moment it runs,
// and the two directions do not name the same thing. Outbound, the caller is the
// local cluster and already sends local names, so the stamp goes first and reads
// them before the translator rewrites them to the peer's. Inbound, the caller is
// the peer and sends the peer's names, so the stamp goes last and reads what the
// translator rewrote them to.
//
// Local is the name worth having because that is what the encryption config is
// keyed by. Stamping a peer name would miss the per-namespace overrides and fall
// back to the default key policy, and it would do it silently, since an
// unrecognized namespace is indistinguishable from one that has no override.
//
// NB: Unary only.
//
// A replication stream is scoped to a shard, and one shard carries tasks for
// many namespaces, so there is no single namespace a stream could be stamped
// with. Sealing those payloads needs the namespace resolved per task as the
// message is walked, not once per stream.
func stampAndTranslate(callerNamesLocalNamespaces bool, translate *interceptor.TranslationInterceptor) []grpc.UnaryServerInterceptor {
	if translate == nil {
		return []grpc.UnaryServerInterceptor{interceptor.StampNamespace}
	}

	if callerNamesLocalNamespaces {
		return []grpc.UnaryServerInterceptor{interceptor.StampNamespace, translate.Intercept}
	}

	return []grpc.UnaryServerInterceptor{translate.Intercept, interceptor.StampNamespace}
}

func (s *simpleGRPCServer) Start() {
	metrics.GRPCServerStarted.WithLabelValues(s.name).Inc()
	go func() {
		s.logger.Info("Starting TCP-TLS gRPC server", tag.Name(s.name), tag.Address(s.listener.Addr().String()))
		defer s.logger.Info("TCP-TLS gRPC server closed as requested", tag.Name(s.name), tag.Address(s.listener.Addr().String()))
		for s.lifetime.Err() == nil {
			err := s.server.Serve(s.listener)
			if s.lifetime.Err() != nil {
				// Cluster is closing, just exit.
				return
			}
			if err != nil {
				s.logger.Warn("GRPC server failed", tag.NewStringTag("direction", "outbound"),
					tag.Address(s.listener.Addr().String()), tag.Error(err))
				if err == io.EOF {
					metrics.GRPCServerStopped.WithLabelValues(s.name, "eof").Inc()
				} else if !errors.Is(err, grpc.ErrServerStopped) {
					metrics.GRPCServerStopped.WithLabelValues(s.name, "unknown").Inc()
				}
			}
			time.Sleep(1 * time.Second)
		}
	}()
	// The basic net.Listen, grpc.Server, and ClientConn are not context-aware, so make sure they clean up on context close.
	context.AfterFunc(s.lifetime, func() {
		metrics.GRPCServerStopped.WithLabelValues(s.name, "none").Inc()
		s.server.GracefulStop()
		_ = s.listener.Close()
	})
}

func (s *simpleGRPCServer) CanAcceptConnections() bool {
	return true
}

func (s *simpleGRPCServer) CanMakeCalls() bool {
	return true
}

func (s *simpleGRPCServer) Describe() string {
	return fmt.Sprintf("[simpleGRPCServer %s listening on %s. lifetime.Err: %v]", s.name, s.listener.Addr(), s.lifetime.Err())
}

func (s *simpleGRPCServer) Name() string {
	return s.name
}

func (d describableClientConn) Describe() string {
	return fmt.Sprintf("[grpc.ClientConn %s, state=%s]", d.Target(), d.GetState().String())
}

func (d describableClientConn) CanMakeCalls() bool {
	return true
}
