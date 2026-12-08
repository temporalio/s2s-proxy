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

func TestTLSConfigIsEnabled(t *testing.T) {
	for _, test := range []struct {
		name        string
		settings    TLSConfig
		wantEnabled bool
	}{
		{name: "empty"},
		{name: "certificate only", settings: TLSConfig{CertificatePath: "cert.pem"}},
		{name: "key only", settings: TLSConfig{KeyPath: "key.pem"}},
		{name: "CA path only", settings: TLSConfig{RemoteCAPath: "root.pem"}},
		{name: "skip verification only", settings: TLSConfig{SkipCAVerification: true}},
		{name: "keypair", settings: TLSConfig{CertificatePath: "cert.pem", KeyPath: "key.pem"}, wantEnabled: true},
		{name: "server name only", settings: TLSConfig{CAServerName: "server.example"}, wantEnabled: true},
		{name: "server name and CA", settings: TLSConfig{CAServerName: "server.example", RemoteCAPath: "root.pem"}, wantEnabled: true},
		{name: "server name and partial keypair", settings: TLSConfig{CAServerName: "server.example", CertificatePath: "cert.pem"}, wantEnabled: true},
		{name: "server name, CA and keypair", settings: TLSConfig{CAServerName: "server.example", RemoteCAPath: "root.pem", CertificatePath: "cert.pem", KeyPath: "key.pem"}, wantEnabled: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.wantEnabled, test.settings.IsEnabled())
		})
	}
}

func TestServerTLSCertificateCompatibilityWarning(t *testing.T) {
	settings := writeTestTLSIdentity(t, "server.example")
	for _, test := range []struct {
		name        string
		serverName  string
		wantWarning bool
	}{
		{name: "matching name", serverName: settings.CAServerName},
		{name: "mismatched name", serverName: "mismatch.example", wantWarning: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			logger := log.NewMockLogger(gomock.NewController(t))
			logger.EXPECT().Info(gomock.Any(), gomock.Any()).AnyTimes()
			if test.wantWarning {
				logger.EXPECT().Warn("Client does not support our certificate", gomock.Cond(func(fields []tag.Tag) bool {
					if len(fields) != 1 {
						return false
					}
					field := fields[0]
					message, _ := field.Value().(string)
					return field.Key() == "error" && strings.Contains(message, test.serverName)
				}))
			}
			server, err := GetServerTLSConfig(settings, logger)
			require.NoError(t, err)

			serverConn, clientConn := net.Pipe()
			t.Cleanup(func() { _ = serverConn.Close() })
			t.Cleanup(func() { _ = clientConn.Close() })
			selectedConfig, err := server.GetConfigForClient(&tls.ClientHelloInfo{
				Conn:              serverConn,
				ServerName:        test.serverName,
				SupportedVersions: []uint16{tls.VersionTLS13},
				SignatureSchemes:  []tls.SignatureScheme{tls.ECDSAWithP256AndSHA256},
			})
			require.NoError(t, err)
			require.Nil(t, selectedConfig)
		})
	}
}

func TestUnconfiguredServerTLSReturnsNilConfig(t *testing.T) {
	server, err := GetServerTLSConfig(TLSConfig{}, log.NewNoopLogger())
	require.NoError(t, err)
	require.Nil(t, server)
}

func TestServerTLSReportsMissingCredentialFiles(t *testing.T) {
	identity := writeTestTLSIdentity(t, "server.example")
	missingFile := filepath.Join(t.TempDir(), "missing.pem")
	missingKey := identity
	missingKey.KeyPath = missingFile
	missingCA := identity
	missingCA.RemoteCAPath = missingFile
	for _, test := range []struct {
		name     string
		settings TLSConfig
		wantErr  string
	}{
		{name: "server key", settings: missingKey, wantErr: "failed to load cert-key pair"},
		{name: "client CA", settings: missingCA, wantErr: "failed to read CACert"},
	} {
		t.Run(test.name, func(t *testing.T) {
			server, err := GetServerTLSConfig(test.settings, log.NewNoopLogger())
			require.ErrorIs(t, err, os.ErrNotExist)
			require.ErrorContains(t, err, test.wantErr)
			require.Nil(t, server)
		})
	}
}

func TestServerTLSDisablesSessionResumption(t *testing.T) {
	identity := writeTestTLSIdentity(t, "server.example")

	for _, test := range []struct {
		mode       string
		version    uint16
		clientAuth tls.ClientAuthType
	}{
		{mode: "server-only", version: tls.VersionTLS12, clientAuth: tls.NoClientCert},
		{mode: "server-only", version: tls.VersionTLS13, clientAuth: tls.NoClientCert},
		{mode: "mutual", version: tls.VersionTLS12, clientAuth: tls.RequireAndVerifyClientCert},
		{mode: "mutual", version: tls.VersionTLS13, clientAuth: tls.RequireAndVerifyClientCert},
	} {
		t.Run(test.mode+"/"+tls.VersionName(test.version), func(t *testing.T) {
			serverSettings, clientSettings := identity, identity
			serverSettings.CAServerName = ""
			if test.clientAuth == tls.NoClientCert {
				serverSettings.SkipCAVerification = true
				serverSettings.RemoteCAPath = ""
				clientSettings.CertificatePath = ""
				clientSettings.KeyPath = ""
			}
			server, err := GetServerTLSConfig(serverSettings, log.NewNoopLogger())
			require.NoError(t, err)
			require.Equal(t, test.clientAuth, server.ClientAuth)
			client, err := GetClientTLSConfig(clientSettings)
			require.NoError(t, err)
			client.MinVersion = test.version
			client.MaxVersion = test.version
			cache := tls.NewLRUClientSessionCache(1)
			client.ClientSessionCache = cache

			initial, err := exchangeTLSData(t, server, client)
			require.NoError(t, err, "initial exchange")
			require.Equal(t, test.version, initial.Version)
			require.NotEmpty(t, initial.VerifiedChains, "client verified the server certificate")
			_, cached := cache.Get(client.ServerName)
			require.False(t, cached, "initial exchange issued a session ticket")

			reconnect, err := exchangeTLSData(t, server, client)
			require.NoError(t, err, "reconnect")
			require.False(t, reconnect.DidResume, "reconnect resumed a prior session")
			_, cached = cache.Get(client.ServerName)
			require.False(t, cached, "reconnect issued a session ticket")
		})
	}
}

func TestMutualTLSRejectsMissingOrUntrustedClientCertificate(t *testing.T) {
	identity := writeTestTLSIdentity(t, "server.example")
	server, err := GetServerTLSConfig(identity, log.NewNoopLogger())
	require.NoError(t, err)
	untrustedIdentity := writeTestTLSIdentity(t, "untrusted.example")
	untrusted, err := tls.LoadX509KeyPair(untrustedIdentity.CertificatePath, untrustedIdentity.KeyPath)
	require.NoError(t, err)
	identity.CertificatePath = ""
	identity.KeyPath = ""
	client, err := GetClientTLSConfig(identity)
	require.NoError(t, err)
	client.MinVersion = tls.VersionTLS13
	client.MaxVersion = tls.VersionTLS13

	for _, test := range []struct {
		name        string
		certificate *tls.Certificate
		checkError  func(*testing.T, error)
	}{
		{name: "missing", checkError: func(t *testing.T, err error) {
			require.ErrorContains(t, err, "client didn't provide a certificate")
		}},
		{name: "untrusted", certificate: &untrusted, checkError: func(t *testing.T, err error) {
			require.ErrorAs(t, err, new(x509.UnknownAuthorityError))
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := client.Clone()
			if test.certificate != nil {
				// Force the offer even though the server does not advertise this issuer.
				client.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
					return test.certificate, nil
				}
			}
			_, err := exchangeTLSData(t, server, client)
			test.checkError(t, err)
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
	deadline := time.Now().Add(timeout)
	listener, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer func() { _ = listener.Close() }()
	require.NoError(t, listener.SetDeadline(deadline))
	clientConn, err := net.DialTimeout("tcp", listener.Addr().String(), timeout)
	require.NoError(t, err)
	defer func() { _ = clientConn.Close() }()
	serverConn, err := listener.Accept()
	require.NoError(t, err)
	defer func() { _ = serverConn.Close() }()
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
