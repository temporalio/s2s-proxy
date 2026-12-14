package encryption

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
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

func TestServerTLSHandshakeHardening(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	cert := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		DNSNames:              []string{"proxy.example"},
		NotAfter:              time.Now().Add(time.Hour),
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	certDER, err := x509.CreateCertificate(rand.Reader, cert, cert, &key.PublicKey, key)
	require.NoError(t, err)
	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	dir := t.TempDir()
	certPath, keyPath := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	require.NoError(t, os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER}), 0600))
	require.NoError(t, os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0600))

	logger := log.NewMockLogger(gomock.NewController(t))
	logger.EXPECT().Info(gomock.Any(), gomock.Any()).AnyTimes()
	server, err := GetServerTLSConfig(TLSConfig{CertificatePath: certPath, KeyPath: keyPath, RemoteCAPath: certPath}, logger)
	require.NoError(t, err)
	require.True(t, server.SessionTicketsDisabled)

	conn, peer := net.Pipe()
	t.Cleanup(func() { _ = conn.Close() })
	t.Cleanup(func() { _ = peer.Close() })
	hello := &tls.ClientHelloInfo{
		Conn:              conn,
		ServerName:        "other.example",
		SupportedVersions: []uint16{tls.VersionTLS13},
	}
	compatibilityErr := hello.SupportsCertificate(&server.Certificates[0])
	require.Error(t, compatibilityErr)
	logger.EXPECT().Warn("Client does not support our certificate", gomock.Cond(func(fields []tag.Tag) bool {
		return len(fields) == 1 && fields[0].Key() == "error" && fields[0].Value() == compatibilityErr.Error()
	}))
	selected, err := server.GetConfigForClient(hello)
	require.NoError(t, err)
	require.Nil(t, selected)
}
