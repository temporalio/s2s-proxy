package proxy

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"os"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	failurepb "go.temporal.io/api/failure/v1"
	historypb "go.temporal.io/api/history/v1"
	namespacepb "go.temporal.io/api/namespace/v1"
	"go.temporal.io/api/operatorservice/v1"
	schedulepb "go.temporal.io/api/schedule/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	workflowpb "go.temporal.io/api/workflow/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/proxy/pkg/codec"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/server/api/adminservice/v1"
	persistencespb "go.temporal.io/server/api/persistence/v1"
	replicationspb "go.temporal.io/server/api/replication/v1"
	schedulespb "go.temporal.io/server/api/schedule/v1"
	"go.temporal.io/server/client/history"
	"go.temporal.io/server/common/api"
	"go.temporal.io/server/common/log"
	"go.temporal.io/server/common/log/tag"
	"go.temporal.io/server/common/persistence/serialization"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/temporalio/s2s-proxy/auth"
	"github.com/temporalio/s2s-proxy/config"
	"github.com/temporalio/s2s-proxy/encryption"
	"github.com/temporalio/s2s-proxy/endtoendtest/testservices"
	"github.com/temporalio/s2s-proxy/interceptor"
	"github.com/temporalio/s2s-proxy/logging"
	"github.com/temporalio/s2s-proxy/metrics"
	"github.com/temporalio/s2s-proxy/transport/grpcutil"
	"github.com/temporalio/s2s-proxy/transport/mux"
)

const (
	localFVI  = 10
	remoteFVI = 20
)

func init() {
	_ = os.Setenv("TEMPORAL_TEST_LOG_LEVEL", "error")
	mux.MuxManagerStartDelay = 0
}

func getDynamicPorts(t *testing.T, num int) []string {
	listeners := make([]net.Listener, num)
	output := make([]string, num)
	for i := range num {
		var err error
		listeners[i], err = net.Listen("tcp", "localhost:0")
		require.NoError(t, err)
		output[i] = listeners[i].Addr().String()
	}
	// Ensure the listeners aren't sitting on the ports
	for _, l := range listeners {
		_ = l.Close()
	}
	t.Log("Prepared ports:", output)
	return output
}

type pairedLocalClusterConnection struct {
	localTemporal        *testservices.TemporalServerWithListen
	cancelLocalTemporal  context.CancelFunc
	remoteTemporal       *testservices.TemporalServerWithListen
	cancelRemoteTemporal context.CancelFunc
	localCC              *ClusterConnection
	cancelLocalCC        context.CancelFunc
	remoteCC             *ClusterConnection
	cancelRemoteCC       context.CancelFunc
	clientFromLocal      *grpc.ClientConn
	clientFromRemote     *grpc.ClientConn
	addresses            plccAddresses
}
type plccAddresses struct {
	localTemporalAddr   string
	remoteTemporalAddr  string
	localProxyOutbound  string
	remoteProxyInbound  string
	localProxyInbound   string
	remoteProxyOutbound string
}

func getDynamicPlccAddresses(t *testing.T) plccAddresses {
	a := plccAddresses{}
	addresses := getDynamicPorts(t, 6)
	// Server listening ports can be visualized like this:
	//  0          1                          2       3                             4        5
	// local, ->outbound | local proxy | <-inbound, inbound-> | remote proxy | <-outbound, remote
	// Outbound traffic goes from 0->1->3->5
	// Inbound traffic goes from 5->4->2->0
	a.localTemporalAddr, a.remoteTemporalAddr = addresses[0], addresses[5]
	a.localProxyOutbound, a.remoteProxyInbound = addresses[1], addresses[3]
	a.localProxyInbound, a.remoteProxyOutbound = addresses[2], addresses[4]
	return a
}

func (plcc *pairedLocalClusterConnection) StartAll(t *testing.T) {
	plcc.localTemporal.Start()
	var localCtx context.Context
	localCtx, plcc.cancelLocalTemporal = context.WithCancel(t.Context())
	context.AfterFunc(localCtx, plcc.localTemporal.Stop)
	plcc.remoteTemporal.Start()
	var remoteCtx context.Context
	remoteCtx, plcc.cancelRemoteTemporal = context.WithCancel(t.Context())
	context.AfterFunc(remoteCtx, plcc.remoteTemporal.Stop)
	plcc.remoteCC.Start()
	plcc.localCC.Start()
}

func makeTCPClusterConfig(name string, localFvi int64, remoteFvi int64, replicationEndpoint string,
	localServer string, localToRemoteServer string, remoteToLocalServer string, remoteServer string,
) config.ClusterConnConfig {
	return config.ClusterConnConfig{
		Name: name,
		Local: config.ClusterDefinition{
			ConnectionType: config.ConnTypeTCP,
			TcpServer: config.TCPTLSInfo{
				ConnectionString: remoteToLocalServer,
			},
			TcpClient: config.TCPTLSInfo{
				ConnectionString: localServer,
			},
		},
		Remote: config.ClusterDefinition{
			ConnectionType: config.ConnTypeTCP,
			TcpServer: config.TCPTLSInfo{
				ConnectionString: localToRemoteServer,
			},
			TcpClient: config.TCPTLSInfo{
				ConnectionString: remoteServer,
			},
		},
		FVITranslation: config.IntMapping{
			Local:  localFvi,
			Remote: remoteFvi,
		},
		ReplicationEndpoint: replicationEndpoint,
	}
}

func makeMuxClusterConfig(name string, client config.ConnectionType,
	localFVI int64, remoteFVI int64, replicationEndpoint string, localTemporal string, outboundServer string, muxAddr string,
	edits ...func(connConfig *config.ClusterConnConfig),
) config.ClusterConnConfig {
	cc := config.ClusterConnConfig{
		Name:                name,
		ReplicationEndpoint: replicationEndpoint,
		FVITranslation: config.IntMapping{
			Local:  localFVI,
			Remote: remoteFVI,
		},
		Local: config.ClusterDefinition{
			ConnectionType: config.ConnTypeTCP,
			TcpServer: config.TCPTLSInfo{
				ConnectionString: outboundServer,
			},
			TcpClient: config.TCPTLSInfo{
				ConnectionString: localTemporal,
			},
		},
		Remote: config.ClusterDefinition{
			ConnectionType: client,
			MuxAddressInfo: config.TCPTLSInfo{
				ConnectionString: muxAddr,
				// No TLS
			},
		},
	}
	for _, f := range edits {
		f(&cc)
	}
	return cc
}

func makeEchoServer(name string, listenAddress string, logger log.Logger) *testservices.TemporalServerWithListen {
	logger.Info("Starting echo server", tag.NewStringTag("name", name), tag.Address(listenAddress))
	return testservices.NewTemporalAPIServer(name,
		testservices.NewEchoAdminService(name, nil, logger),
		testservices.NewEchoWorkflowService(name, logger),
		nil, listenAddress, logger)
}

func newPairedLocalClusterConnection(t *testing.T, isMux bool, loggers logging.LoggerProvider) *pairedLocalClusterConnection {
	a := getDynamicPlccAddresses(t)

	localTemporal := makeEchoServer("local", a.localTemporalAddr, loggers.Get("root"))
	remoteTemporal := makeEchoServer("remote", a.remoteTemporalAddr, loggers.Get("root"))

	var localCC, remoteCC *ClusterConnection
	var cancelLocalCC, cancelRemoteCC context.CancelFunc
	var err error
	if !isMux {
		var localCtx context.Context
		localCtx, cancelLocalCC = context.WithCancel(t.Context())
		localCC, err = NewClusterConnection(localCtx, makeTCPClusterConfig("TCP-only Connection Local Proxy",
			localFVI, remoteFVI, a.localProxyOutbound, a.localTemporalAddr, a.localProxyInbound, a.localProxyOutbound, a.remoteProxyInbound), nil, loggers)
		require.NoError(t, err)

		var remoteCtx context.Context
		remoteCtx, cancelRemoteCC = context.WithCancel(t.Context())
		remoteCC, err = NewClusterConnection(remoteCtx, makeTCPClusterConfig("TCP-only Connection Remote Proxy",
			remoteFVI, localFVI, a.remoteProxyOutbound, a.remoteTemporalAddr, a.remoteProxyInbound, a.remoteProxyOutbound, a.localProxyInbound), nil, loggers)
		require.NoError(t, err)
	} else {
		var localCtx context.Context
		localCtx, cancelLocalCC = context.WithCancel(t.Context())
		localCC, err = NewClusterConnection(localCtx, makeMuxClusterConfig("Mux Connection Local Establishing Proxy",
			config.ConnTypeMuxClient, localFVI, remoteFVI, a.localProxyOutbound, a.localTemporalAddr, a.localProxyOutbound, a.remoteProxyInbound), nil, loggers)
		require.NoError(t, err)

		var remoteCtx context.Context
		remoteCtx, cancelRemoteCC = context.WithCancel(t.Context())
		remoteCC, err = NewClusterConnection(remoteCtx, makeMuxClusterConfig("Mux Connection Remote Receiving Proxy",
			config.ConnTypeMuxServer, remoteFVI, localFVI, a.remoteProxyOutbound, a.remoteTemporalAddr, a.remoteProxyOutbound, a.remoteProxyInbound), nil, loggers)
		require.NoError(t, err)
	}
	clientFromLocal, err := grpc.NewClient(a.localProxyOutbound, grpcutil.MakeDialOptions(nil, metrics.GetStandardGRPCClientInterceptor("outbound-local"))...)
	require.NoError(t, err)
	clientFromRemote, err := grpc.NewClient(a.remoteProxyOutbound, grpcutil.MakeDialOptions(nil, metrics.GetStandardGRPCClientInterceptor("outbound-remote"))...)
	require.NoError(t, err)
	return &pairedLocalClusterConnection{
		localTemporal:    localTemporal,
		remoteTemporal:   remoteTemporal,
		localCC:          localCC,
		cancelLocalCC:    cancelLocalCC,
		remoteCC:         remoteCC,
		cancelRemoteCC:   cancelRemoteCC,
		clientFromLocal:  clientFromLocal,
		clientFromRemote: clientFromRemote,
		addresses:        a,
	}
}

// runNamespaceChain sends req through the namespace interceptors a server in the
// given direction installs, and reports what StampNamespace left on the context
// along with the namespace the handler finally saw. The second value is what
// tells the two orderings apart: both directions must stamp the local name, but
// only one of them hands the handler a rewritten request.
func runNamespaceChain(
	t *testing.T,
	callerNamesLocalNamespaces bool,
	req *workflowservice.StartWorkflowExecutionRequest,
) (stamped string, handlerSaw string) {
	t.Helper()

	// Mirrors NewClusterConnection: the outbound server is handed the
	// local-to-remote map and the inbound server its inverse.
	translation := config.StringTranslator{
		Mappings: []config.StringMapping{{Local: "local-ns", Remote: "remote-ns"}},
	}
	nsTranslations, err := translation.AsLocalToRemoteBiMap()
	require.NoError(t, err)
	if !callerNamesLocalNamespaces {
		nsTranslations = nsTranslations.Inverse()
	}

	logger := log.NewNoopLogger()
	translate := interceptor.NewTranslationInterceptor(logger, []interceptor.Translator{
		interceptor.NewNamespaceNameTranslator(logger,
			nsTranslations.AsMap(), nsTranslations.Inverse().AsMap()),
	})

	info := &grpc.UnaryServerInfo{FullMethod: api.WorkflowServicePrefix + "StartWorkflowExecution"}
	handler := grpc.UnaryHandler(func(ctx context.Context, r any) (any, error) {
		stamped, _ = ctx.Value(interceptor.NamespaceKey).(string)
		handlerSaw = r.(*workflowservice.StartWorkflowExecutionRequest).GetNamespace()

		return &workflowservice.StartWorkflowExecutionResponse{}, nil
	})

	chain := stampAndTranslate(callerNamesLocalNamespaces, translate)
	for i := len(chain) - 1; i >= 0; i-- {
		next, intercept := handler, chain[i]
		handler = func(ctx context.Context, r any) (any, error) {
			return intercept(ctx, r, info, next)
		}
	}

	_, err = handler(t.Context(), req)
	require.NoError(t, err)

	return stamped, handlerSaw
}

func TestListenersRejectIncompleteServerTLS(t *testing.T) {
	const expectedError = "server TLS requires both certificatePath and keyPath"
	logger := log.NewNoopLogger()
	nsTranslations, err := (&config.StringTranslator{}).AsLocalToRemoteBiMap()
	require.NoError(t, err)
	server := serverConfiguration{
		nsTranslations: nsTranslations,
		loggers:        logging.NewLoggerProvider(logger, config.NewMockConfigProvider(config.S2SProxyConfig{})),
	}
	for _, test := range []struct {
		name string
		tls  encryption.TLSConfig
	}{
		{name: "certificate only", tls: encryption.TLSConfig{CertificatePath: "cert.pem"}},
		{name: "key only", tls: encryption.TLSConfig{KeyPath: "key.pem"}},
		{name: "server name only", tls: encryption.TLSConfig{CAServerName: "server.example"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Run("gRPC", func(t *testing.T) {
				address := getDynamicPorts(t, 1)[0]
				tcpServer := server
				tcpServer.clusterDefinition.TcpServer = config.TCPTLSInfo{ConnectionString: address, TLSConfig: test.tls}
				_, _, err := createTCPServer(t.Context(), tcpServer)
				require.ErrorContains(t, err, expectedError)

				// The failed startup must release the port while the lifetime is still active.
				listener, err := net.Listen("tcp", address)
				require.NoError(t, err, "rebind %s after failed startup", address)
				require.NoError(t, listener.Close())
			})

			t.Run("mux", func(t *testing.T) {
				settings := config.TCPTLSInfo{ConnectionString: "127.0.0.1:0", TLSConfig: test.tls}
				metricLabels := []string{settings.ConnectionString, string(config.ConnTypeMuxServer), t.Name()}
				_, err := mux.NewMuxReceiverProvider(t.Context(), t.Name(), nil, 1, settings, metricLabels, logger)
				require.ErrorContains(t, err, expectedError)
			})
		})
	}
}

func TestTCPClusterConnection(t *testing.T) {
	loggerProvider := logging.NewLoggerProvider(log.NewTestLogger(), config.NewMockConfigProvider(config.S2SProxyConfig{}))
	plcc := newPairedLocalClusterConnection(t, false, loggerProvider)
	plcc.StartAll(t)

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	resp, err := adminservice.NewAdminServiceClient(plcc.clientFromLocal).DescribeCluster(ctx, &adminservice.DescribeClusterRequest{})
	require.NoErrorf(t, err, "Got error from remote server. Configs:\nlocal %s\nremote %s", plcc.localCC.Describe(), plcc.remoteCC.Describe())
	require.Equal(t, int64(remoteFVI), resp.FailoverVersionIncrement, "Should see remote FVI from the local outbound")
	require.Equal(t, "remote-EchoAdminService", resp.ClusterName, "Should see remote EchoAdminService from the local outbound")
	cancel()
	ctx, cancel = context.WithTimeout(context.Background(), time.Second)
	resp, err = adminservice.NewAdminServiceClient(plcc.clientFromRemote).DescribeCluster(ctx, &adminservice.DescribeClusterRequest{})
	require.NoErrorf(t, err, "Got error from remote server. Configs:\nlocal %s\nremote %s", plcc.localCC.Describe(), plcc.remoteCC.Describe())
	require.Equal(t, int64(localFVI), resp.FailoverVersionIncrement, "Should see local FVI from the remote outbound")
	require.Equal(t, "local-EchoAdminService", resp.ClusterName, "Should see local EchoAdminService from the remote outbound")
	cancel()
}

func TestMuxClusterConnection(t *testing.T) {
	loggerProvider := logging.NewLoggerProvider(log.NewTestLogger(), config.NewMockConfigProvider(config.S2SProxyConfig{}))
	plcc := newPairedLocalClusterConnection(t, true, loggerProvider)
	plcc.StartAll(t)
	t.Log("Started plcc")

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	resp, err := adminservice.NewAdminServiceClient(plcc.clientFromLocal).DescribeCluster(ctx, &adminservice.DescribeClusterRequest{})
	require.NoErrorf(t, err, "Got error from remote server. Configs:\nlocal %s\nremote %s", plcc.localCC.Describe(), plcc.remoteCC.Describe())
	require.Equal(t, int64(remoteFVI), resp.FailoverVersionIncrement, "Should see remote FVI from the local outbound")
	require.Equal(t, "remote-EchoAdminService", resp.ClusterName, "Should see remote EchoAdminService from the local outbound")
	t.Log("Called remote!")
	cancel()
	ctx, cancel = context.WithTimeout(t.Context(), time.Second)
	resp, err = adminservice.NewAdminServiceClient(plcc.clientFromRemote).DescribeCluster(ctx, &adminservice.DescribeClusterRequest{})
	require.NoErrorf(t, err, "Got error from remote server. Configs:\nlocal %s\nremote %s", plcc.localCC.Describe(), plcc.remoteCC.Describe())
	require.Equal(t, int64(localFVI), resp.FailoverVersionIncrement, "Should see local FVI from the remote outbound")
	require.Equal(t, "local-EchoAdminService", resp.ClusterName, "Should see local EchoAdminService from the remote outbound")
	t.Log("Finished!")
	cancel()
}

func TestMuxCCFailover(t *testing.T) {
	loggerProvider := logging.NewLoggerProvider(log.NewTestLogger(), config.NewMockConfigProvider(config.S2SProxyConfig{}))
	plcc := newPairedLocalClusterConnection(t, true, loggerProvider)
	plcc.StartAll(t)

	plcc.cancelRemoteCC()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	_, err := adminservice.NewAdminServiceClient(plcc.clientFromRemote).DescribeCluster(ctx, &adminservice.DescribeClusterRequest{})
	require.Error(t, err)
	cancel()
	newConnection, err := NewClusterConnection(t.Context(),
		makeMuxClusterConfig("newRemoteMux", config.ConnTypeMuxServer, remoteFVI, localFVI, plcc.addresses.remoteProxyOutbound,
			plcc.addresses.remoteTemporalAddr, plcc.addresses.remoteProxyOutbound, plcc.addresses.remoteProxyInbound,
			func(cc *config.ClusterConnConfig) { cc.Remote.MuxCount = 5 }), nil, loggerProvider)
	require.NoError(t, err)
	newConnection.Start()
	// Wait for localCC's client retry...
	timeout := time.Now().Add(2 * time.Second)
	var resp *adminservice.DescribeClusterResponse
	err = errors.New("didn't complete a single request")
	for time.Now().Before(timeout) {
		ctx, cancel = context.WithTimeout(t.Context(), time.Second)
		resp, err = adminservice.NewAdminServiceClient(plcc.clientFromRemote).DescribeCluster(ctx, &adminservice.DescribeClusterRequest{})
		if err == nil {
			break
		}
	}
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.Equal(t, "local-EchoAdminService", resp.ClusterName, "Local cluster connection should have reconnected")
	cancel()
	ctx, cancel = context.WithTimeout(t.Context(), time.Second)
	resp, err = adminservice.NewAdminServiceClient(plcc.clientFromLocal).DescribeCluster(ctx, &adminservice.DescribeClusterRequest{})
	require.NoError(t, err)
	require.Equal(t, "remote-EchoAdminService", resp.ClusterName, "Local cluster connection should have reconnected")
	cancel()
}

func TestNewProxyReportsConfigurationErrors(t *testing.T) {
	loggers := logging.NewLoggerProvider(log.NewTestLogger(), config.NewMockConfigProvider(config.S2SProxyConfig{}))

	t.Run("no cluster connections", func(t *testing.T) {
		_, err := NewProxy(config.NewMockConfigProvider(config.S2SProxyConfig{}), loggers, auth.EmptyCredentialProvider{})
		require.EqualError(t, err, "cannot create proxy: clusterConnections is empty")
	})

	t.Run("a cluster connection that cannot be built", func(t *testing.T) {
		a := getDynamicPlccAddresses(t)
		broken := makeTCPClusterConfig("broken", localFVI, remoteFVI, a.localProxyOutbound,
			a.localTemporalAddr, a.localProxyInbound, a.localProxyOutbound, a.remoteProxyInbound)
		broken.Local.ConnectionType = "not-a-connection-type"

		_, err := NewProxy(config.NewMockConfigProvider(config.S2SProxyConfig{
			ClusterConnections: []config.ClusterConnConfig{broken},
		}), loggers, auth.EmptyCredentialProvider{})
		require.Error(t, err)
		require.Contains(t, err.Error(), `cannot create cluster connection "broken"`)
	})

	t.Run("an invalid encryption config", func(t *testing.T) {
		a := getDynamicPlccAddresses(t)
		cc := makeTCPClusterConfig("encrypted", localFVI, remoteFVI, a.localProxyOutbound,
			a.localTemporalAddr, a.localProxyInbound, a.localProxyOutbound, a.remoteProxyInbound)
		cc.EncryptionConfig = config.EncryptionConfig{
			Enabled: true,
			Default: &config.KeyPolicy{URI: "vault://typo", Duration: time.Hour},
		}

		// Config is checked before anything is built, so a bad key URI costs no
		// listeners and the error names the field that caused it.
		_, err := NewProxy(config.NewMockConfigProvider(config.S2SProxyConfig{
			ClusterConnections: []config.ClusterConnConfig{cc},
		}), loggers, auth.EmptyCredentialProvider{})
		require.ErrorContains(t, err, "cannot create proxy: invalid config: ")
		require.ErrorContains(t, err, "clusterConnections[0].encryption.default: uri: invalid key URI: vault://typo")
	})
}

func TestNewProxyRejectsDuplicateClusterConnectionNames(t *testing.T) {
	loggers := logging.NewLoggerProvider(log.NewTestLogger(), config.NewMockConfigProvider(config.S2SProxyConfig{}))
	a := getDynamicPlccAddresses(t)
	first := makeTCPClusterConfig("same", localFVI, remoteFVI, a.localProxyOutbound,
		a.localTemporalAddr, a.localProxyInbound, a.localProxyOutbound, a.remoteProxyInbound)
	second := makeTCPClusterConfig("same", remoteFVI, localFVI, a.remoteProxyOutbound,
		a.remoteTemporalAddr, a.remoteProxyInbound, a.remoteProxyOutbound, a.localProxyInbound)

	_, err := NewProxy(config.NewMockConfigProvider(config.S2SProxyConfig{
		ClusterConnections: []config.ClusterConnConfig{first, second},
	}), loggers, auth.EmptyCredentialProvider{})
	require.EqualError(t, err, `cannot create proxy: duplicate cluster connection name "same"`)
}

func TestTCPListenerIsReleasedWhenNeverStarted(t *testing.T) {
	loggers := logging.NewLoggerProvider(log.NewTestLogger(), config.NewMockConfigProvider(config.S2SProxyConfig{}))
	a := getDynamicPlccAddresses(t)

	ctx, cancel := context.WithCancel(t.Context())
	cc, err := NewClusterConnection(ctx, makeTCPClusterConfig("abandoned", localFVI, remoteFVI,
		a.localProxyOutbound, a.localTemporalAddr, a.localProxyInbound, a.localProxyOutbound,
		a.remoteProxyInbound), nil, loggers)
	require.NoError(t, err)

	cancel() // never Started

	// A TCP connection builds an inbound and an outbound server, and both bind a socket.
	for _, address := range []string{a.localProxyInbound, a.localProxyOutbound} {
		require.Eventually(t, func() bool {
			l, err := net.Listen("tcp", address)
			if err != nil {
				return false
			}
			_ = l.Close()
			return true
		}, 5*time.Second, 50*time.Millisecond, "listener on %s was never released", address)
	}
	runtime.KeepAlive(cc)
}

func TestProxyStampAndTranslateNamespace(t *testing.T) {
	t.Run("outbound stamps the name the local cluster sent, before translation", func(t *testing.T) {
		stamped, handlerSaw := runNamespaceChain(t, true,
			&workflowservice.StartWorkflowExecutionRequest{Namespace: "local-ns"})

		require.Equal(t, "local-ns", stamped)
		require.Equal(t, "remote-ns", handlerSaw,
			"the translator still has to rewrite the request on its way to the peer")
	})

	t.Run("inbound stamps the local name, after translation", func(t *testing.T) {
		stamped, handlerSaw := runNamespaceChain(t, false,
			&workflowservice.StartWorkflowExecutionRequest{Namespace: "remote-ns"})

		require.Equal(t, "local-ns", stamped,
			"stamping the peer's name would miss the encryption config's per-namespace overrides")
		require.Equal(t, "local-ns", handlerSaw)
	})

	t.Run("without translation configured the stamp is the whole chain", func(t *testing.T) {
		for _, callerNamesLocalNamespaces := range []bool{true, false} {
			require.Len(t, stampAndTranslate(callerNamesLocalNamespaces, nil), 1)
		}
	})
}

func TestBuildProxyServerEncryptsEachServiceWithItsEncryptor(t *testing.T) {
	var payload, admin []string
	encryptors := connEncryptors{
		payload: &interceptor.Encryptor{
			UnaryClientInterceptor: func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
				payload = append(payload, method)
				return invoker(ctx, method, req, reply, cc, opts...)
			},
		},
		admin: &interceptor.AdminEncryptor{
			Unary: func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
				admin = append(admin, method)
				return invoker(ctx, method, req, reply, cc, opts...)
			},
		},
	}

	nsTranslations, err := (&config.StringTranslator{}).AsLocalToRemoteBiMap()
	require.NoError(t, err)

	upstreamConn := &recordingConn{}
	server, err := buildProxyServer(serverConfiguration{
		name:           "test",
		directionLabel: "outbound",
		client:         upstream{conn: upstreamConn, encryptors: encryptors},
		managedClient:  upstream{conn: &recordingConn{}},
		nsTranslations: nsTranslations,
		loggers:        logging.NewLoggerProvider(log.NewTestLogger(), config.NewMockConfigProvider(config.S2SProxyConfig{})),
	}, encryption.TLSConfig{}, func(int32, int32) {}, t.Context())
	require.NoError(t, err)

	listener, err := net.Listen("tcp", "localhost:0")
	require.NoError(t, err)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)

	conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	_, err = workflowservice.NewWorkflowServiceClient(conn).
		StartWorkflowExecution(t.Context(), &workflowservice.StartWorkflowExecutionRequest{})
	require.NoError(t, err)
	_, err = operatorservice.NewOperatorServiceClient(conn).
		ListNexusEndpoints(t.Context(), &operatorservice.ListNexusEndpointsRequest{})
	require.NoError(t, err)
	_, err = adminservice.NewAdminServiceClient(conn).
		DeleteWorkflowExecution(t.Context(), &adminservice.DeleteWorkflowExecutionRequest{})
	require.NoError(t, err)

	require.Equal(t, []string{
		workflowservice.WorkflowService_StartWorkflowExecution_FullMethodName,
		operatorservice.OperatorService_ListNexusEndpoints_FullMethodName,
	}, payload)
	require.Equal(t, []string{adminservice.AdminService_DeleteWorkflowExecution_FullMethodName}, admin)
	require.Len(t, upstreamConn.invoked, 3, "every call still has to reach the upstream")
}

func TestConnEncryptorsWrapConns(t *testing.T) {
	cc := &recordingConn{}

	t.Run("the zero value leaves conns alone", func(t *testing.T) {
		require.Same(t, cc, connEncryptors{}.payloadConn(cc))
		require.Same(t, cc, connEncryptors{}.adminConn(cc))
	})

	t.Run("admin streams go through the admin encryptor", func(t *testing.T) {
		var streamed []string
		e := connEncryptors{admin: &interceptor.AdminEncryptor{
			Unary: func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
				return invoker(ctx, method, req, reply, cc, opts...)
			},
			Stream: func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
				streamed = append(streamed, method)
				return streamer(ctx, desc, cc, method, opts...)
			},
		}}

		_, err := e.adminConn(cc).NewStream(t.Context(), &grpc.StreamDesc{}, "/admin/Stream")
		require.NoError(t, err)
		require.Equal(t, []string{"/admin/Stream"}, streamed)
	})
}

// recordingWorkflowService remembers the last StartWorkflowExecution request it
// was sent, so a test can see what a payload looked like when it arrived.
type recordingWorkflowService struct {
	workflowservice.UnimplementedWorkflowServiceServer

	mu          sync.Mutex
	last        *workflowservice.StartWorkflowExecutionRequest
	queryResult *commonpb.Payload
}

func (s *recordingWorkflowService) StartWorkflowExecution(_ context.Context, req *workflowservice.StartWorkflowExecutionRequest) (*workflowservice.StartWorkflowExecutionResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.last = req
	return &workflowservice.StartWorkflowExecutionResponse{}, nil
}

// QueryWorkflow answers with whatever setQueryResult left, or a plaintext result
// when it left nothing, so a test can see what a response payload looked like
// by the time it left the proxy.
func (s *recordingWorkflowService) QueryWorkflow(context.Context, *workflowservice.QueryWorkflowRequest) (*workflowservice.QueryWorkflowResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	result := s.queryResult
	if result == nil {
		result = plainPayload(`"answer"`)
	}
	return &workflowservice.QueryWorkflowResponse{QueryResult: &commonpb.Payloads{Payloads: []*commonpb.Payload{result}}}, nil
}

// DescribeNamespace knows one namespace, "ns" with ID testNamespaceID, so
// admin payloads can be bound to its name.
func (s *recordingWorkflowService) DescribeNamespace(_ context.Context, req *workflowservice.DescribeNamespaceRequest) (*workflowservice.DescribeNamespaceResponse, error) {
	if req.GetId() != testNamespaceID {
		return nil, status.Errorf(codes.NotFound, "no namespace with ID %q", req.GetId())
	}

	return &workflowservice.DescribeNamespaceResponse{NamespaceInfo: &namespacepb.NamespaceInfo{Id: testNamespaceID, Name: "ns"}}, nil
}

func (s *recordingWorkflowService) setQueryResult(p *commonpb.Payload) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queryResult = p
}

func (s *recordingWorkflowService) lastInput(t *testing.T) *commonpb.Payload {
	s.mu.Lock()
	defer s.mu.Unlock()
	require.NotNil(t, s.last, "no StartWorkflowExecution request arrived")
	require.Len(t, s.last.GetInput().GetPayloads(), 1)
	return s.last.GetInput().GetPayloads()[0]
}

// startRecordingCluster serves a recording workflow service and a recording
// admin service at address, standing in for one cluster's frontend.
func startRecordingCluster(t *testing.T, address string) (*recordingWorkflowService, *recordingAdminService) {
	listener, err := net.Listen("tcp", address)
	require.NoError(t, err)

	svc := &recordingWorkflowService{}
	admin := &recordingAdminService{}
	server := grpc.NewServer()
	workflowservice.RegisterWorkflowServiceServer(server, svc)
	adminservice.RegisterAdminServiceServer(server, admin)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	return svc, admin
}

// recordingAdminService sends the configured responses on replication streams
// and uses the first response for GetDLQReplicationMessages. Streams stay open
// until the caller goes away.
type recordingAdminService struct {
	adminservice.UnimplementedAdminServiceServer

	mu         sync.Mutex
	next       []*adminservice.StreamWorkflowReplicationMessagesResponse
	lastImport *adminservice.ImportWorkflowExecutionRequest
	// describedNamespaces are the namespace IDs whose runs' histories were read.
	describedNamespaces []string
	history             func(*adminservice.GetWorkflowExecutionRawHistoryV2Request) (*adminservice.GetWorkflowExecutionRawHistoryV2Response, error)
}

// GetWorkflowExecutionRawHistoryV2 says every run started on an ordinary task
// queue, so the proxy's run classification finds a customer run and seals as
// before.
func (s *recordingAdminService) GetWorkflowExecutionRawHistoryV2(_ context.Context, req *adminservice.GetWorkflowExecutionRawHistoryV2Request) (*adminservice.GetWorkflowExecutionRawHistoryV2Response, error) {
	s.mu.Lock()
	s.describedNamespaces = append(s.describedNamespaces, req.GetNamespaceId())
	history := s.history
	s.mu.Unlock()
	if history != nil {
		return history(req)
	}

	blob, err := serialization.NewSerializer().SerializeEvents([]*historypb.HistoryEvent{{
		EventId:   1,
		EventType: enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED,
		Attributes: &historypb.HistoryEvent_WorkflowExecutionStartedEventAttributes{
			WorkflowExecutionStartedEventAttributes: &historypb.WorkflowExecutionStartedEventAttributes{
				TaskQueue: &taskqueuepb.TaskQueue{Name: "customer-tq"},
			},
		},
	}})
	if err != nil {
		return nil, err
	}

	return &adminservice.GetWorkflowExecutionRawHistoryV2Response{HistoryBatches: []*commonpb.DataBlob{blob}}, nil
}

func (s *recordingAdminService) setHistory(handler func(*adminservice.GetWorkflowExecutionRawHistoryV2Request) (*adminservice.GetWorkflowExecutionRawHistoryV2Response, error)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.history = handler
}

func (s *recordingAdminService) described() []string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return slices.Clone(s.describedNamespaces)
}

func (s *recordingAdminService) ImportWorkflowExecution(_ context.Context, req *adminservice.ImportWorkflowExecutionRequest) (*adminservice.ImportWorkflowExecutionResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastImport = req
	return &adminservice.ImportWorkflowExecutionResponse{}, nil
}

// importedInput returns the workflow input in the history of the last import,
// which must hold one batch of one started event.
func (s *recordingAdminService) importedInput(t *testing.T) *commonpb.Payload {
	s.mu.Lock()
	defer s.mu.Unlock()
	require.NotNil(t, s.lastImport, "no ImportWorkflowExecution request arrived")
	require.Len(t, s.lastImport.GetHistoryBatches(), 1)

	events, err := serialization.NewSerializer().DeserializeEvents(s.lastImport.GetHistoryBatches()[0])
	require.NoError(t, err)
	require.Len(t, events, 1)
	input := events[0].GetWorkflowExecutionStartedEventAttributes().GetInput().GetPayloads()
	require.Len(t, input, 1)
	return input[0]
}

func (s *recordingAdminService) setNext(responses ...*adminservice.StreamWorkflowReplicationMessagesResponse) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.next = responses
}

func (s *recordingAdminService) getNext() []*adminservice.StreamWorkflowReplicationMessagesResponse {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.next
}

func (s *recordingAdminService) StreamWorkflowReplicationMessages(stream adminservice.AdminService_StreamWorkflowReplicationMessagesServer) error {
	for _, response := range s.getNext() {
		if err := stream.Send(response); err != nil {
			return err
		}
	}

	<-stream.Context().Done()
	return nil
}

func (s *recordingAdminService) GetDLQReplicationMessages(context.Context, *adminservice.GetDLQReplicationMessagesRequest) (*adminservice.GetDLQReplicationMessagesResponse, error) {
	responses := s.getNext()
	if len(responses) == 0 {
		return &adminservice.GetDLQReplicationMessagesResponse{}, nil
	}
	return &adminservice.GetDLQReplicationMessagesResponse{
		ReplicationTasks: responses[0].GetMessages().GetReplicationTasks(),
	}, nil
}

func plainPayload(data string) *commonpb.Payload {
	return &commonpb.Payload{
		Metadata: map[string][]byte{codec.MetadataEncoding: []byte("json/plain")},
		Data:     []byte(data),
	}
}

func workflowClient(t *testing.T, address string) workflowservice.WorkflowServiceClient {
	conn, err := grpc.NewClient(address, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	return workflowservice.NewWorkflowServiceClient(conn)
}

func startWorkflowWithInput(t *testing.T, address string, input *commonpb.Payload) {
	_, err := workflowClient(t, address).StartWorkflowExecution(t.Context(),
		&workflowservice.StartWorkflowExecutionRequest{
			Namespace: "ns",
			Input:     &commonpb.Payloads{Payloads: []*commonpb.Payload{input}},
		})
	require.NoError(t, err)
}

// encryptingConnection is a cluster connection between two recording workflow
// services, with encryption configured under testEncryptionKeyURI.
type encryptingConnection struct {
	local, remote           *recordingWorkflowService
	localAdmin, remoteAdmin *recordingAdminService
	outbound, inbound       string
}

var testEncryptionKeyURI = "testing://" + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32))

func startEncryptingConnection(t *testing.T, enabled bool, edits ...func(*config.ClusterConnConfig)) encryptingConnection {
	ports := getDynamicPorts(t, 4)
	localTemporalAddr, remoteTemporalAddr, proxyOutbound, proxyInbound := ports[0], ports[1], ports[2], ports[3]

	c := encryptingConnection{outbound: proxyOutbound, inbound: proxyInbound}
	c.remote, c.remoteAdmin = startRecordingCluster(t, remoteTemporalAddr)
	c.local, c.localAdmin = startRecordingCluster(t, localTemporalAddr)

	cfg := makeTCPClusterConfig("encrypting", localFVI, remoteFVI, proxyOutbound,
		localTemporalAddr, proxyInbound, proxyOutbound, remoteTemporalAddr)
	cfg.EncryptionConfig = config.EncryptionConfig{
		Enabled:          enabled,
		Default:          &config.KeyPolicy{URI: testEncryptionKeyURI, Duration: time.Hour},
		NamespaceBinding: config.NamespaceBindingOff,
	}
	for _, edit := range edits {
		edit(&cfg)
	}

	loggers := logging.NewLoggerProvider(log.NewTestLogger(), config.NewMockConfigProvider(config.S2SProxyConfig{}))
	cc, err := NewClusterConnection(t.Context(), cfg, nil, loggers)
	require.NoError(t, err)
	cc.Start()

	return c
}

// sealedPayload returns data the way the peer holds it: sealed on its way out
// through c.
func (c encryptingConnection) sealedPayload(t *testing.T, data string) *commonpb.Payload {
	startWorkflowWithInput(t, c.outbound, plainPayload(data))
	return c.remote.lastInput(t)
}

func queryResult(t *testing.T, address string) *commonpb.Payload {
	resp, err := workflowClient(t, address).QueryWorkflow(t.Context(), &workflowservice.QueryWorkflowRequest{Namespace: "ns"})
	require.NoError(t, err)
	require.Len(t, resp.GetQueryResult().GetPayloads(), 1)
	return resp.GetQueryResult().GetPayloads()[0]
}

func encodingOf(p *commonpb.Payload) string {
	return string(p.GetMetadata()[codec.MetadataEncoding])
}

func TestClusterConnectionEncryption(t *testing.T) {
	c := startEncryptingConnection(t, true)
	remote, local, proxyOutbound, proxyInbound := c.remote, c.local, c.outbound, c.inbound

	t.Run("outbound payloads reach the remote sealed", func(t *testing.T) {
		startWorkflowWithInput(t, proxyOutbound, plainPayload(`"secret"`))

		got := remote.lastInput(t)
		require.Equal(t, codec.EncryptionEncoding, string(got.GetMetadata()[codec.MetadataEncoding]))
		require.NotContains(t, string(got.GetData()), "secret")
	})

	t.Run("inbound payloads the peer holds sealed reach the local cluster opened", func(t *testing.T) {
		startWorkflowWithInput(t, proxyInbound, c.sealedPayload(t, `"round-trip"`))

		got := local.lastInput(t)
		require.Equal(t, "json/plain", string(got.GetMetadata()[codec.MetadataEncoding]))
		require.Equal(t, `"round-trip"`, string(got.GetData()))
	})

	t.Run("local responses reach the peer sealed", func(t *testing.T) {
		got := queryResult(t, proxyInbound)
		require.Equal(t, codec.EncryptionEncoding, encodingOf(got))
		require.NotContains(t, string(got.GetData()), "answer")
	})
}

func TestClusterConnectionEncryptionAlreadySealed(t *testing.T) {
	// The customer's codec encrypted these before they reached the proxy, so
	// they cross as they are, for the customer's codec to open again.
	c := startEncryptingConnection(t, true, func(cc *config.ClusterConnConfig) {
		cc.EncryptionConfig.AlreadySealedEncodings = []string{"binary/customer-encrypted"}
	})

	theirs := func() *commonpb.Payload {
		return &commonpb.Payload{
			Metadata: map[string][]byte{codec.MetadataEncoding: []byte("binary/customer-encrypted")},
			Data:     []byte("their-ciphertext"),
		}
	}

	t.Run("outbound", func(t *testing.T) {
		startWorkflowWithInput(t, c.outbound, theirs())
		require.True(t, proto.Equal(theirs(), c.remote.lastInput(t)))
	})

	t.Run("inbound responses", func(t *testing.T) {
		c.local.setQueryResult(theirs())
		require.True(t, proto.Equal(theirs(), queryResult(t, c.inbound)))
	})
}

func TestClusterConnectionEncryptionDisabled(t *testing.T) {
	// Disabled with keys still configured is what switching encryption off
	// leaves behind. Nothing is sealed any more, but what was sealed while it
	// was on still opens, in both directions. The payloads are sealed by an
	// enabled connection under the same key, as they would have been before.
	sealer := startEncryptingConnection(t, true)
	c := startEncryptingConnection(t, false)

	t.Run("outbound payloads reach the remote as sent", func(t *testing.T) {
		startWorkflowWithInput(t, c.outbound, plainPayload(`"plain"`))

		got := c.remote.lastInput(t)
		require.Equal(t, "json/plain", encodingOf(got))
		require.Equal(t, `"plain"`, string(got.GetData()))
	})

	t.Run("inbound payloads the peer holds sealed reach the local cluster opened", func(t *testing.T) {
		startWorkflowWithInput(t, c.inbound, sealer.sealedPayload(t, `"from-peer"`))

		got := c.local.lastInput(t)
		require.Equal(t, "json/plain", encodingOf(got))
		require.Equal(t, `"from-peer"`, string(got.GetData()))
	})

	t.Run("sealed responses from the remote are opened", func(t *testing.T) {
		c.remote.setQueryResult(sealer.sealedPayload(t, `"stored-sealed"`))

		got := queryResult(t, c.outbound)
		require.Equal(t, "json/plain", encodingOf(got))
		require.Equal(t, `"stored-sealed"`, string(got.GetData()))
	})

	t.Run("local responses reach the peer as sent", func(t *testing.T) {
		got := queryResult(t, c.inbound)
		require.Equal(t, "json/plain", encodingOf(got))
		require.Equal(t, `"answer"`, string(got.GetData()))
	})
}

func TestNewEncryptorsAreNilWithoutKeys(t *testing.T) {
	// No encryption block at all: nothing to seal or open with, and no reason to
	// visit a single payload.
	outbound, inbound, err := newEncryptors(t.Context(), config.EncryptionConfig{}, nil, nil, nil, config.CredentialIdentityDefault, nil, log.NewTestLogger())
	require.NoError(t, err)
	require.Equal(t, connEncryptors{}, outbound)
	require.Equal(t, connEncryptors{}, inbound)
}

func TestEncryptorsClassifyRunsWithSystemWorkflows(t *testing.T) {
	// Not parallel: swaps the package-level admin encryptor constructor.
	for _, tt := range []struct {
		name            string
		enabled         bool
		systemWorkflows bool
	}{
		{"enabled, binding off", true, true},
		{"disabled, binding off", false, true},
		{"system workflows off", true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var got []interceptor.AdminEncryptorConfig
			orig := newAdminEncryptor
			newAdminEncryptor = func(c interceptor.AdminEncryptorConfig) (*interceptor.AdminEncryptor, error) {
				got = append(got, c)
				return orig(c)
			}
			t.Cleanup(func() { newAdminEncryptor = orig })

			cfg := config.EncryptionConfig{
				Enabled:          tt.enabled,
				SystemWorkflows:  tt.systemWorkflows,
				Default:          &config.KeyPolicy{URI: testEncryptionKeyURI, Duration: time.Hour},
				NamespaceBinding: config.NamespaceBindingOff,
			}
			_, _, err := newEncryptors(t.Context(), cfg, nil, nil, nil, config.CredentialIdentityDefault, nil, log.NewTestLogger())
			require.NoError(t, err)

			require.Len(t, got, 2)
			for _, c := range got {
				require.Nil(t, c.Namespaces, "binding is off, so the binder gets no names")
				if !tt.systemWorkflows {
					require.Nil(t, c.Runs, "with system workflows off, no run is classified")
					continue
				}
				require.NotNil(t, c.Runs)
				require.NotNil(t, c.RunObserver)
			}
			if tt.systemWorkflows {
				require.Same(t, got[0].Runs, got[1].Runs, "both sides share one classifier")
			}
		})
	}
}

// refusingConn is a local cluster that refuses every call as permission
// denied, and counts them.
type refusingConn struct{ calls atomic.Int32 }

func (c *refusingConn) Invoke(context.Context, string, any, any, ...grpc.CallOption) error {
	c.calls.Add(1)
	return status.Error(codes.PermissionDenied, "not for you")
}

func (c *refusingConn) NewStream(context.Context, *grpc.StreamDesc, string, ...grpc.CallOption) (grpc.ClientStream, error) {
	return nil, status.Error(codes.Unimplemented, "no streams")
}

func TestNewEncryptorsChecksRunLookupsWithTheProxysOwnCredentials(t *testing.T) {
	for _, tt := range []struct {
		identity        config.CredentialIdentity
		systemWorkflows bool
		wantErr         bool
	}{
		{config.CredentialIdentityProxy, true, true},
		{config.CredentialIdentityStrip, true, true},
		// The caller's credentials, which the lookups use, don't exist yet.
		{config.CredentialIdentityDefault, true, false},
		{config.CredentialIdentityProxy, false, false},
	} {
		t.Run(fmt.Sprintf("%s, system workflows %t", tt.identity, tt.systemWorkflows), func(t *testing.T) {
			cfg := config.EncryptionConfig{
				Enabled:          true,
				SystemWorkflows:  tt.systemWorkflows,
				Default:          &config.KeyPolicy{URI: testEncryptionKeyURI, Duration: time.Hour},
				NamespaceBinding: config.NamespaceBindingOff,
			}
			local := &refusingConn{}
			_, _, err := newEncryptors(t.Context(), cfg, nil, local, nil, tt.identity, nil, log.NewTestLogger())
			if !tt.wantErr {
				require.NoError(t, err)
				require.Zero(t, local.calls.Load(), "nothing is checked")
				return
			}

			require.ErrorContains(t, err, "encryption.systemWorkflows")
			require.ErrorContains(t, err, "DescribeNamespace refused")
			require.ErrorContains(t, err, "GetWorkflowExecutionRawHistoryV2 refused")
		})
	}
}

// recvReplication opens a replication stream through address, as a history
// service would, and returns the first response or error.
func recvReplication(t *testing.T, address string) (*adminservice.StreamWorkflowReplicationMessagesResponse, error) {
	t.Helper()
	return openReplicationStream(t, address).Recv()
}

func openReplicationStream(t *testing.T, address string) adminservice.AdminService_StreamWorkflowReplicationMessagesClient {
	t.Helper()

	conn, err := grpc.NewClient(address, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	ctx = metadata.NewOutgoingContext(ctx, history.EncodeClusterShardMD(
		history.ClusterShardID{ClusterID: 1, ShardID: 1},
		history.ClusterShardID{ClusterID: 2, ShardID: 1},
	))

	stream, err := adminservice.NewAdminServiceClient(conn).StreamWorkflowReplicationMessages(ctx)
	require.NoError(t, err)

	return stream
}

func replicationOf(tasks ...*replicationspb.ReplicationTask) *adminservice.StreamWorkflowReplicationMessagesResponse {
	return &adminservice.StreamWorkflowReplicationMessagesResponse{
		Attributes: &adminservice.StreamWorkflowReplicationMessagesResponse_Messages{
			Messages: &replicationspb.WorkflowReplicationMessages{ReplicationTasks: tasks},
		},
	}
}

// testNamespaceID is the ID of "ns" on the recording cluster.
const testNamespaceID = "ns-id"

// activityReplicationTaskIn is activityReplicationTask for the namespace with
// ID id.
// classifyFailures is how many times a run in namespace ID id has failed
// classification so far, in any test.
func classifyFailures(id string) float64 {
	return testutil.ToFloat64(metrics.EncryptionRunClassifyFailures.WithLabelValues(id))
}

func activityReplicationTaskIn(id string, details ...*commonpb.Payload) *replicationspb.ReplicationTask {
	task := activityReplicationTask(details...)
	task.GetSyncActivityTaskAttributes().NamespaceId = id
	return task
}

func activityReplicationTask(details ...*commonpb.Payload) *replicationspb.ReplicationTask {
	return &replicationspb.ReplicationTask{
		Attributes: &replicationspb.ReplicationTask_SyncActivityTaskAttributes{
			SyncActivityTaskAttributes: &replicationspb.SyncActivityTaskAttributes{
				// Real tasks always name their run, and the proxy looks the run up
				// to tell system runs from customer runs.
				NamespaceId: testNamespaceID,
				WorkflowId:  "workflow",
				RunId:       "run",
				Details:     &commonpb.Payloads{Payloads: details},
			},
		},
	}
}

func hsmReplicationTask(state string) *replicationspb.ReplicationTask {
	return &replicationspb.ReplicationTask{
		Attributes: &replicationspb.ReplicationTask_SyncHsmAttributes{
			SyncHsmAttributes: &replicationspb.SyncHSMAttributes{
				StateMachineNode: &persistencespb.StateMachineNode{Data: []byte(state)},
			},
		},
	}
}

func activityDetail(t *testing.T, r *adminservice.StreamWorkflowReplicationMessagesResponse) *commonpb.Payload {
	t.Helper()

	tasks := r.GetMessages().GetReplicationTasks()
	require.Len(t, tasks, 1)
	details := tasks[0].GetSyncActivityTaskAttributes().GetDetails().GetPayloads()
	require.Len(t, details, 1)

	return details[0]
}

func TestClusterConnectionEncryptsReplicationStreams(t *testing.T) {
	c := startEncryptingConnection(t, true)

	t.Run("local replication reaches the peer sealed", func(t *testing.T) {
		// The peer pulls from the local cluster through the inbound port.
		c.localAdmin.setNext(replicationOf(activityReplicationTask(plainPayload(`"heartbeat"`))))

		resp, err := recvReplication(t, c.inbound)
		require.NoError(t, err)

		got := activityDetail(t, resp)
		require.Equal(t, codec.EncryptionEncoding, encodingOf(got))
		require.NotContains(t, string(got.GetData()), "heartbeat")
	})

	t.Run("sealed replication from the peer reaches the local cluster opened", func(t *testing.T) {
		c.localAdmin.setNext(replicationOf(activityReplicationTask(plainPayload(`"round-trip"`))))
		sealedResp, err := recvReplication(t, c.inbound)
		require.NoError(t, err)
		require.Equal(t, codec.EncryptionEncoding, encodingOf(activityDetail(t, sealedResp)), "the peer holds it sealed")

		// The local cluster pulls from the peer through the outbound port.
		c.remoteAdmin.setNext(sealedResp)
		resp, err := recvReplication(t, c.outbound)
		require.NoError(t, err)

		got := activityDetail(t, resp)
		require.Equal(t, "json/plain", encodingOf(got))
		require.Equal(t, `"round-trip"`, string(got.GetData()))
	})

	t.Run("opaque state fails the stream rather than leaking", func(t *testing.T) {
		c.localAdmin.setNext(replicationOf(hsmReplicationTask("hsm-state")))

		resp, err := recvReplication(t, c.inbound)
		require.Nil(t, resp)
		require.Equal(t, codes.Internal, status.Code(err), "got %v", err)
	})

	t.Run("unary admin responses reach the peer sealed", func(t *testing.T) {
		c.localAdmin.setNext(replicationOf(activityReplicationTask(plainPayload(`"dlq"`))))

		conn, err := grpc.NewClient(c.inbound, grpc.WithTransportCredentials(insecure.NewCredentials()))
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })

		resp, err := adminservice.NewAdminServiceClient(conn).
			GetDLQReplicationMessages(t.Context(), &adminservice.GetDLQReplicationMessagesRequest{})
		require.NoError(t, err)

		got := resp.GetReplicationTasks()[0].GetSyncActivityTaskAttributes().GetDetails().GetPayloads()[0]
		require.Equal(t, codec.EncryptionEncoding, encodingOf(got))
		require.NotContains(t, string(got.GetData()), "dlq")
	})
}

func TestClusterConnectionKeepsReplicatingAfterMissingRun(t *testing.T) {
	c := startEncryptingConnection(t, true, func(cfg *config.ClusterConnConfig) {
		cfg.EncryptionConfig.SystemWorkflows = true
	})
	const staleRunID = "deleted-run"
	history := describeResp(t, "customer-tq")
	runHistory := func(req *adminservice.GetWorkflowExecutionRawHistoryV2Request) (*adminservice.GetWorkflowExecutionRawHistoryV2Response, error) {
		if req.GetExecution().GetRunId() == staleRunID {
			return nil, status.Error(codes.NotFound, "run deleted")
		}
		return history, nil
	}
	c.localAdmin.setHistory(runHistory)
	c.remoteAdmin.setHistory(runHistory)

	stale := activityReplicationTask(c.sealedPayload(t, `"stale"`))
	stale.GetSyncActivityTaskAttributes().RunId = staleRunID
	live := activityReplicationTask(c.sealedPayload(t, `"live"`))
	c.remoteAdmin.setNext(replicationOf(stale), replicationOf(live))

	stream := openReplicationStream(t, c.outbound)
	for _, want := range []string{`"stale"`, `"live"`} {
		resp, err := stream.Recv()
		require.NoError(t, err)
		require.True(t, proto.Equal(plainPayload(want), activityDetail(t, resp)))
	}
	require.Equal(t, []string{testNamespaceID, testNamespaceID}, c.localAdmin.described())
	require.Equal(t, []string{testNamespaceID}, c.remoteAdmin.described(), "only the missing run required a sender lookup")
}

func TestClusterConnectionOpensScheduleBatchUsingSenderHistory(t *testing.T) {
	t.Run("replication stream", func(t *testing.T) {
		testOpensScheduleBatchUsingSenderHistory(t, false)
	})
	t.Run("raw history resend", func(t *testing.T) {
		testOpensScheduleBatchUsingSenderHistory(t, true)
	})
}

func testOpensScheduleBatchUsingSenderHistory(t *testing.T, resend bool) {
	t.Helper()
	c := startEncryptingConnection(t, true, func(cfg *config.ClusterConnConfig) {
		cfg.EncryptionConfig.SystemWorkflows = true
	})
	customerInput := c.sealedPayload(t, `"schedule input"`)
	require.Equal(t, codec.EncryptionEncoding, encodingOf(customerInput))

	// The later batch carries no queue. The local lookup misses on the
	// stream and hits a lock-related deadline during a resend.
	c.localAdmin.setHistory(func(*adminservice.GetWorkflowExecutionRawHistoryV2Request) (*adminservice.GetWorkflowExecutionRawHistoryV2Response, error) {
		if resend {
			return nil, status.Error(codes.DeadlineExceeded, "waiting for workflow lock")
		}
		return nil, status.Error(codes.NotFound, "run not applied locally")
	})
	dc := converter.GetDefaultDataConverter()
	update, err := dc.ToPayload(&schedulespb.FullUpdateRequest{
		Schedule: &schedulepb.Schedule{
			Action: &schedulepb.ScheduleAction{
				Action: &schedulepb.ScheduleAction_StartWorkflow{
					StartWorkflow: &workflowpb.NewWorkflowExecutionInfo{
						Input: &commonpb.Payloads{Payloads: []*commonpb.Payload{customerInput}},
					},
				},
			},
		},
	})
	require.NoError(t, err)
	laterPage := historyResp(t, &historypb.HistoryEvent{
		EventId:   5,
		EventType: enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_SIGNALED,
		Attributes: &historypb.HistoryEvent_WorkflowExecutionSignaledEventAttributes{
			WorkflowExecutionSignaledEventAttributes: &historypb.WorkflowExecutionSignaledEventAttributes{
				Input: &commonpb.Payloads{Payloads: []*commonpb.Payload{update}},
			},
		},
	})
	const workflowID, runID = "temporal-sys-scheduler:schedule", "new-run"
	const resendStartEventID = 4
	firstPage := describeResp(t, "temporal-sys-per-ns-tq")
	c.remoteAdmin.setHistory(func(req *adminservice.GetWorkflowExecutionRawHistoryV2Request) (*adminservice.GetWorkflowExecutionRawHistoryV2Response, error) {
		if req.GetStartEventId() == resendStartEventID {
			return laterPage, nil
		}
		return firstPage, nil
	})

	var openedBatch *commonpb.DataBlob
	if resend {
		conn, err := grpc.NewClient(c.outbound, grpc.WithTransportCredentials(insecure.NewCredentials()))
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })

		resp, err := adminservice.NewAdminServiceClient(conn).GetWorkflowExecutionRawHistoryV2(
			t.Context(), &adminservice.GetWorkflowExecutionRawHistoryV2Request{
				NamespaceId:  testNamespaceID,
				Execution:    &commonpb.WorkflowExecution{WorkflowId: workflowID, RunId: runID},
				StartEventId: resendStartEventID,
			})
		require.NoError(t, err)
		require.Len(t, resp.GetHistoryBatches(), 1)
		openedBatch = resp.GetHistoryBatches()[0]
		require.Equal(t, []string{testNamespaceID, testNamespaceID}, c.remoteAdmin.described(), "resend plus classification lookup")
	} else {
		c.remoteAdmin.setNext(replicationOf(&replicationspb.ReplicationTask{
			Attributes: &replicationspb.ReplicationTask_HistoryTaskAttributes{
				HistoryTaskAttributes: &replicationspb.HistoryTaskAttributes{
					NamespaceId: testNamespaceID,
					WorkflowId:  workflowID,
					RunId:       runID,
					Events:      laterPage.GetHistoryBatches()[0],
				},
			},
		}))

		resp, err := recvReplication(t, c.outbound)
		require.NoError(t, err)
		tasks := resp.GetMessages().GetReplicationTasks()
		require.Len(t, tasks, 1)
		openedBatch = tasks[0].GetHistoryTaskAttributes().GetEvents()
		require.Equal(t, []string{testNamespaceID}, c.remoteAdmin.described(), "classification lookup")
	}
	events, err := serialization.NewSerializer().DeserializeEvents(openedBatch)
	require.NoError(t, err)
	require.Len(t, events, 1)
	got := events[0].GetWorkflowExecutionSignaledEventAttributes().GetInput().GetPayloads()
	require.Len(t, got, 1)
	opened := new(schedulespb.FullUpdateRequest)
	require.NoError(t, dc.FromPayload(got[0], opened))
	input := opened.GetSchedule().GetAction().GetStartWorkflow().GetInput().GetPayloads()
	require.Len(t, input, 1)
	require.True(t, proto.Equal(plainPayload(`"schedule input"`), input[0]), "the nested customer input was opened")
	require.Equal(t, []string{testNamespaceID}, c.localAdmin.described())
}

func TestClusterConnectionEncryptsFailures(t *testing.T) {
	c := startEncryptingConnection(t, true, func(cc *config.ClusterConnConfig) { cc.EncryptionConfig.Failures = true })

	want := &failurepb.Failure{Message: "secret message", StackTrace: "secret stack"}
	failedTask := func(f *failurepb.Failure) *replicationspb.ReplicationTask {
		return &replicationspb.ReplicationTask{
			Attributes: &replicationspb.ReplicationTask_SyncActivityTaskAttributes{
				SyncActivityTaskAttributes: &replicationspb.SyncActivityTaskAttributes{
					NamespaceId: testNamespaceID, WorkflowId: "workflow", RunId: "run", LastFailure: f,
				},
			},
		}
	}
	lastFailure := func(r *adminservice.StreamWorkflowReplicationMessagesResponse) *failurepb.Failure {
		return r.GetMessages().GetReplicationTasks()[0].GetSyncActivityTaskAttributes().GetLastFailure()
	}

	// The peer pulls from the local cluster through the inbound port.
	c.localAdmin.setNext(replicationOf(failedTask(proto.Clone(want).(*failurepb.Failure))))
	sealedResp, err := recvReplication(t, c.inbound)
	require.NoError(t, err)

	onWire := lastFailure(sealedResp)
	require.Equal(t, "Encoded failure", onWire.GetMessage())
	require.Empty(t, onWire.GetStackTrace())
	require.Equal(t, codec.EncryptionEncoding, encodingOf(onWire.GetEncodedAttributes()))
	require.NotContains(t, string(onWire.GetEncodedAttributes().GetData()), "secret")

	// The local cluster pulls the same task back from the peer through the
	// outbound port.
	c.remoteAdmin.setNext(sealedResp)
	resp, err := recvReplication(t, c.outbound)
	require.NoError(t, err)
	require.True(t, proto.Equal(want, lastFailure(resp)), "got %v", lastFailure(resp))
}

func TestClusterConnectionAllowsOpaquePlaintextWhenAsked(t *testing.T) {
	c := startEncryptingConnection(t, true, func(cc *config.ClusterConnConfig) { cc.EncryptionConfig.AllowOpaquePlaintext = true })
	c.localAdmin.setNext(replicationOf(hsmReplicationTask("hsm-state")))

	resp, err := recvReplication(t, c.inbound)
	require.NoError(t, err)
	require.Equal(t, "hsm-state", string(resp.GetMessages().GetReplicationTasks()[0].GetSyncHsmAttributes().GetStateMachineNode().GetData()))
}

func TestClusterConnectionBindsToThePeerNamespace(t *testing.T) {
	// "ns" is called "peer-ns" on the peer, so that is the label, in both
	// directions, matching what a temporal-proxy in front of the peer derives.
	translated := func(binding config.NamespaceBinding) func(*config.ClusterConnConfig) {
		return func(cc *config.ClusterConnConfig) {
			cc.EncryptionConfig.NamespaceBinding = binding
			cc.NamespaceTranslation = config.StringTranslator{
				Mappings: []config.StringMapping{{Local: "ns", Remote: "peer-ns"}},
			}
		}
	}

	t.Run("outbound payloads reach the peer bound to the peer's name", func(t *testing.T) {
		c := startEncryptingConnection(t, true, translated(config.NamespaceBindingPermissive))
		startWorkflowWithInput(t, c.outbound, plainPayload(`"secret"`))

		require.Equal(t, "peer-ns", string(c.remote.lastInput(t).GetMetadata()[codec.MetadataEncryptionNamespace]))
	})

	t.Run("local responses reach the peer bound to the peer's name", func(t *testing.T) {
		c := startEncryptingConnection(t, true, translated(config.NamespaceBindingPermissive))

		got := queryResult(t, c.inbound)
		require.Equal(t, "peer-ns", string(got.GetMetadata()[codec.MetadataEncryptionNamespace]))
	})

	t.Run("strict opens what the peer holds bound to the peer's name", func(t *testing.T) {
		c := startEncryptingConnection(t, true, translated(config.NamespaceBindingStrict))
		startWorkflowWithInput(t, c.inbound, c.sealedPayload(t, `"round-trip"`))

		got := c.local.lastInput(t)
		require.Equal(t, "json/plain", encodingOf(got))
		require.Equal(t, `"round-trip"`, string(got.GetData()))
	})

	t.Run("replication reaches the peer bound to the peer's name", func(t *testing.T) {
		c := startEncryptingConnection(t, true, func(cc *config.ClusterConnConfig) {
			translated(config.NamespaceBindingPermissive)(cc)
			// Classifying the task's run is what looks its namespace up.
			cc.EncryptionConfig.SystemWorkflows = true
		})
		c.localAdmin.setNext(replicationOf(activityReplicationTaskIn(testNamespaceID, plainPayload(`"heartbeat"`))))

		resp, err := recvReplication(t, c.inbound)
		require.NoError(t, err)
		require.Equal(t, "peer-ns", string(activityDetail(t, resp).GetMetadata()[codec.MetadataEncryptionNamespace]))
		require.Equal(t, []string{testNamespaceID}, c.localAdmin.described(), "runs are looked up by namespace ID")
	})

	t.Run("admin requests naming a namespace are bound to the peer's name", func(t *testing.T) {
		c := startEncryptingConnection(t, true, translated(config.NamespaceBindingPermissive))

		blob, err := serialization.NewSerializer().SerializeEvents([]*historypb.HistoryEvent{{
			EventId:   1,
			EventType: enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED,
			Attributes: &historypb.HistoryEvent_WorkflowExecutionStartedEventAttributes{
				WorkflowExecutionStartedEventAttributes: &historypb.WorkflowExecutionStartedEventAttributes{
					Input: &commonpb.Payloads{Payloads: []*commonpb.Payload{plainPayload(`"imported"`)}},
				},
			},
		}})
		require.NoError(t, err)

		conn, err := grpc.NewClient(c.outbound, grpc.WithTransportCredentials(insecure.NewCredentials()))
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })

		_, err = adminservice.NewAdminServiceClient(conn).ImportWorkflowExecution(t.Context(),
			&adminservice.ImportWorkflowExecutionRequest{Namespace: "ns", HistoryBatches: []*commonpb.DataBlob{blob}})
		require.NoError(t, err)

		got := c.remoteAdmin.importedInput(t)
		require.Equal(t, codec.EncryptionEncoding, encodingOf(got))
		require.Equal(t, "peer-ns", string(got.GetMetadata()[codec.MetadataEncryptionNamespace]))
	})

	t.Run("strict fails replication whose namespace does not resolve", func(t *testing.T) {
		before := classifyFailures("unknown-id")
		c := startEncryptingConnection(t, true, translated(config.NamespaceBindingStrict))
		c.localAdmin.setNext(replicationOf(activityReplicationTaskIn("unknown-id", plainPayload(`"heartbeat"`))))

		// The peer is told the stream failed and why in general, but not which
		// namespace: that stays in this proxy's log.
		resp, err := recvReplication(t, c.inbound)
		require.Nil(t, resp)
		st := status.Convert(err)
		require.Equal(t, codes.Internal, st.Code(), "got %v", err)
		require.Contains(t, st.Message(), "could not seal or open a replication message")
		require.NotContains(t, st.Message(), "unknown-id")
		require.Equal(t, before, classifyFailures("unknown-id"), "binding failed the message, not run classification")
	})

	t.Run("strict fails a unary call whose namespace does not resolve, saying only that", func(t *testing.T) {
		before := classifyFailures("unknown-id")
		c := startEncryptingConnection(t, true, translated(config.NamespaceBindingStrict))
		c.localAdmin.setNext(replicationOf(activityReplicationTaskIn("unknown-id", plainPayload(`"dlq"`))))

		conn, err := grpc.NewClient(c.inbound, grpc.WithTransportCredentials(insecure.NewCredentials()))
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })

		_, err = adminservice.NewAdminServiceClient(conn).
			GetDLQReplicationMessages(t.Context(), &adminservice.GetDLQReplicationMessagesRequest{})
		st := status.Convert(err)
		require.Equal(t, codes.Internal, st.Code(), "got %v", err)
		require.Contains(t, st.Message(), "could not seal or open a replication message")
		require.NotContains(t, st.Message(), "unknown-id")
		require.Equal(t, before, classifyFailures("unknown-id"), "binding failed the call, not run classification")
	})

	t.Run("permissive seals replication whose namespace does not resolve under the replication key's name", func(t *testing.T) {
		c := startEncryptingConnection(t, true, translated(config.NamespaceBindingPermissive))
		c.localAdmin.setNext(replicationOf(activityReplicationTaskIn("unknown-id", plainPayload(`"heartbeat"`))))

		resp, err := recvReplication(t, c.inbound)
		require.NoError(t, err)
		got := activityDetail(t, resp)
		require.Equal(t, codec.EncryptionEncoding, encodingOf(got))
		require.Equal(t, config.ReplicationKeyNamespace, string(got.GetMetadata()[codec.MetadataEncryptionNamespace]))
		require.Empty(t, c.localAdmin.described())
	})

	t.Run("an untranslated namespace is labeled with its own name", func(t *testing.T) {
		c := startEncryptingConnection(t, true, func(cc *config.ClusterConnConfig) {
			cc.EncryptionConfig.NamespaceBinding = config.NamespaceBindingPermissive
		})
		startWorkflowWithInput(t, c.outbound, plainPayload(`"secret"`))

		require.Equal(t, "ns", string(c.remote.lastInput(t).GetMetadata()[codec.MetadataEncryptionNamespace]))
	})
}
