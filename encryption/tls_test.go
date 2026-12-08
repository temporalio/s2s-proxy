package encryption

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	"go.temporal.io/server/common/log"
	"go.temporal.io/server/common/log/tag"
	"go.uber.org/mock/gomock"
)

type (
	tlsTestSuite struct {
		suite.Suite
	}
)

func TestTLSTestSuite(t *testing.T) {
	suite.Run(t, new(tlsTestSuite))
}

func (s *tlsTestSuite) SetupTest() {
}

func (s *tlsTestSuite) AfterTest(suiteName, testName string) {
}

func (s *tlsTestSuite) Test_ClientTLSConfig() {
	tests := []struct {
		name      string
		tlsConfig TLSConfig
		isEnabled bool
	}{
		{
			name: "client-auth-and-server-auth-enabled",
			tlsConfig: TLSConfig{
				CertificatePath: "path",
				KeyPath:         "path",
				CAServerName:    "server",
				RemoteCAPath:    "path",
			},
			isEnabled: true,
		},
		{
			name: "client-auth-enabled",
			tlsConfig: TLSConfig{
				CertificatePath: "path",
				KeyPath:         "path",
			},
			isEnabled: true,
		},
		{
			name: "server-auth-enabled",
			tlsConfig: TLSConfig{
				CAServerName: "server",
				RemoteCAPath: "path",
			},
			isEnabled: true,
		},
		{
			name: "server-auth-enabled-system-roots",
			tlsConfig: TLSConfig{
				CAServerName: "server",
			},
			isEnabled: true,
		},
		{
			name:      "auth-disabled",
			tlsConfig: TLSConfig{},
			isEnabled: false,
		},
		{
			name: "partialauth-server-auth-only",
			tlsConfig: TLSConfig{
				CertificatePath: "path",
				CAServerName:    "server",
			},
			isEnabled: true,
		},
		{
			name: "partialauth-cert-only-disabled",
			tlsConfig: TLSConfig{
				CertificatePath: "path",
			},
			isEnabled: false,
		},
	}

	for _, ts := range tests {
		s.Run(
			ts.name,
			func() {
				s.Equal(ts.isEnabled, ts.tlsConfig.IsEnabled())
			},
		)
	}
}

func TestServerTLSWarnsOnCertificateNameMismatch(t *testing.T) {
	const requestedServerName = "mismatch.example"
	settings := writeTestTLSIdentity(t, "server.example")
	logger := log.NewMockLogger(gomock.NewController(t))
	logger.EXPECT().Info(gomock.Any(), gomock.Any()).AnyTimes()
	logger.EXPECT().Warn("Client does not support our certificate", gomock.Cond(func(fields []tag.Tag) bool {
		if len(fields) != 1 {
			return false
		}
		field := fields[0]
		message, _ := field.Value().(string)
		return field.Key() == "error" && strings.Contains(message, requestedServerName)
	}))
	server, err := GetServerTLSConfig(settings, logger)
	require.NoError(t, err)

	serverConn, clientConn := net.Pipe()
	t.Cleanup(func() { _ = serverConn.Close() })
	t.Cleanup(func() { _ = clientConn.Close() })
	selectedConfig, err := server.GetConfigForClient(&tls.ClientHelloInfo{
		Conn:              serverConn,
		ServerName:        requestedServerName,
		SupportedVersions: []uint16{tls.VersionTLS13},
	})
	require.NoError(t, err)
	require.Nil(t, selectedConfig)
}

func TestUnconfiguredServerTLSReturnsNilConfig(t *testing.T) {
	server, err := GetServerTLSConfig(TLSConfig{}, log.NewNoopLogger())
	require.NoError(t, err)
	require.Nil(t, server)
}

func TestServerOnlyTLSDisablesSessionTickets(t *testing.T) {
	settings := writeTestTLSIdentity(t, "server.example")
	settings.SkipCAVerification = true
	server, err := GetServerTLSConfig(settings, log.NewNoopLogger())
	require.NoError(t, err)
	require.Equal(t, tls.NoClientCert, server.ClientAuth)
	require.True(t, server.SessionTicketsDisabled)
}

func TestServerTLSRequiresFullMutualTLSHandshakes(t *testing.T) {
	settings := writeTestTLSIdentity(t, "server.example")
	untrustedSettings := writeTestTLSIdentity(t, "untrusted.example")
	untrusted, err := tls.LoadX509KeyPair(untrustedSettings.CertificatePath, untrustedSettings.KeyPath)
	require.NoError(t, err)

	for _, version := range []uint16{tls.VersionTLS12, tls.VersionTLS13} {
		t.Run(tls.VersionName(version), func(t *testing.T) {
			server, err := GetServerTLSConfig(settings, log.NewNoopLogger())
			require.NoError(t, err)
			client, err := GetClientTLSConfig(settings)
			require.NoError(t, err)
			client.MinVersion = version
			client.MaxVersion = version
			client.ClientSessionCache = tls.NewLRUClientSessionCache(1)

			for range 2 {
				state, err := exchangeTLSData(t, server, client)
				require.NoError(t, err)
				require.False(t, state.DidResume)
				require.Equal(t, version, state.Version)
			}

			withoutCertificate := client.Clone()
			withoutCertificate.Certificates = nil
			_, err = exchangeTLSData(t, server, withoutCertificate)
			require.ErrorContains(t, err, "client didn't provide a certificate")

			withUntrustedCertificate := client.Clone()
			// Send this certificate even though its issuer is absent from the server's CA list.
			withUntrustedCertificate.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
				return &untrusted, nil
			}
			_, err = exchangeTLSData(t, server, withUntrustedCertificate)
			require.ErrorAs(t, err, new(x509.UnknownAuthorityError))
		})
	}
}

func writeTestTLSIdentity(t *testing.T, name string) TLSConfig {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	now := time.Now()
	// The self-signed certificate serves as both the trust root and the endpoint identity.
	cert := x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: name},
		DNSNames:              []string{name},
		NotBefore:             now.Add(-time.Minute),
		NotAfter:              now.Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	certDER, err := x509.CreateCertificate(rand.Reader, &cert, &cert, &key.PublicKey, key)
	require.NoError(t, err)
	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	dir := t.TempDir()
	certPath := filepath.Join(dir, "cert.pem")
	keyPath := filepath.Join(dir, "key.pem")
	require.NoError(t, os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER}), 0600))
	require.NoError(t, os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0600))
	return TLSConfig{CertificatePath: certPath, KeyPath: keyPath, RemoteCAPath: certPath, CAServerName: name}
}

func exchangeTLSData(t *testing.T, serverConfig, clientConfig *tls.Config) (tls.ConnectionState, error) {
	t.Helper()
	const timeout = 5 * time.Second
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = listener.Close() }()
	clientConn, err := net.DialTimeout("tcp", listener.Addr().String(), timeout)
	require.NoError(t, err)
	defer func() { _ = clientConn.Close() }()
	serverConn, err := listener.Accept()
	require.NoError(t, err)
	defer func() { _ = serverConn.Close() }()
	deadline := time.Now().Add(timeout)
	require.NoError(t, clientConn.SetDeadline(deadline))
	require.NoError(t, serverConn.SetDeadline(deadline))

	serverErrors := make(chan error, 1)
	go func() {
		_, err := tls.Server(serverConn, serverConfig).Write([]byte{1})
		serverErrors <- err
	}()
	client := tls.Client(clientConn, clientConfig)
	// Reading application data also processes any TLS 1.3 tickets before reconnecting.
	var data [1]byte
	_, clientErr := client.Read(data[:])
	if serverErr := <-serverErrors; serverErr != nil {
		return tls.ConnectionState{}, serverErr
	}
	return client.ConnectionState(), clientErr
}
