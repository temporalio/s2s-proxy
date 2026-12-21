package encryption

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	"go.temporal.io/server/common/log"
	"go.temporal.io/server/common/log/tag"
	"go.uber.org/mock/gomock"

	"github.com/temporalio/s2s-proxy/metrics"
)

func TestTLSExpirationTracksLoadedServerAndClientLeaves(t *testing.T) {
	dir := t.TempDir()
	cfg := TLSConfig{
		CertificatePath:    filepath.Join(dir, "tls.crt"),
		KeyPath:            filepath.Join(dir, "tls.key"),
		SkipCAVerification: true,
	}
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	keyDER, err := x509.MarshalPKCS8PrivateKey(privateKey)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(cfg.KeyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0600))

	now := time.Now().Truncate(time.Second)
	writeLeaf := func(serial int64, expiry time.Time) string {
		cert := &x509.Certificate{SerialNumber: big.NewInt(serial), NotBefore: now, NotAfter: expiry}
		der, err := x509.CreateCertificate(rand.Reader, cert, cert, publicKey, privateKey)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(cfg.CertificatePath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0600))
		fingerprint := sha256.Sum256(der)
		return hex.EncodeToString(fingerprint[:])
	}

	originalExpiry := now.Add(24 * time.Hour)
	originalHash := writeLeaf(1, originalExpiry)
	_, err = GetServerTLSConfig(cfg, log.NewTestLogger())
	require.NoError(t, err)
	_, err = GetClientTLSConfig(cfg)
	require.NoError(t, err)

	serverGauge := metrics.TLSCertificateExpiration.WithLabelValues("server", cfg.CertificatePath, originalHash)
	oldClientGauge := metrics.TLSCertificateExpiration.WithLabelValues("client", cfg.CertificatePath, originalHash)
	require.Equal(t, float64(originalExpiry.Unix()), testutil.ToFloat64(serverGauge))
	require.Equal(t, float64(originalExpiry.Unix()), testutil.ToFloat64(oldClientGauge))

	renewedExpiry := now.Add(90 * 24 * time.Hour)
	renewedHash := writeLeaf(2, renewedExpiry)
	_, err = GetClientTLSConfig(cfg)
	require.NoError(t, err)
	newClientGauge := metrics.TLSCertificateExpiration.WithLabelValues("client", cfg.CertificatePath, renewedHash)
	require.Equal(t, float64(renewedExpiry.Unix()), testutil.ToFloat64(newClientGauge))
	require.Equal(t, float64(originalExpiry.Unix()), testutil.ToFloat64(oldClientGauge))
	require.Equal(t, float64(originalExpiry.Unix()), testutil.ToFloat64(serverGauge))
}

func TestObserveTLSLeafWarnsOnParseFailure(t *testing.T) {
	logger := log.NewMockLogger(gomock.NewController(t))
	logger.EXPECT().Warn("Unable to record TLS certificate expiration",
		tag.NewStringTag("tlsRole", "client"),
		tag.NewStringTag("certificatePath", "invalid.crt"),
		gomock.Any())

	observeTLSLeaf(logger, "client", "invalid.crt", tls.Certificate{Certificate: [][]byte{[]byte("invalid DER")}})
}
