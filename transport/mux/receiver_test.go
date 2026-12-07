package mux

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	"go.temporal.io/server/common/log"

	"github.com/temporalio/s2s-proxy/config"
	"github.com/temporalio/s2s-proxy/encryption"
	"github.com/temporalio/s2s-proxy/metrics"
)

func TestMuxReceiverReportsLoadedCertificateExpiration(t *testing.T) {
	dir := t.TempDir()
	certPath := filepath.Join(dir, "tls.crt")
	keyPath := filepath.Join(dir, "tls.key")
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	keyDER, err := x509.MarshalPKCS8PrivateKey(privateKey)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0600))

	now := time.Now().Truncate(time.Second)
	writeCertificate := func(serial int64, expiry time.Time) {
		cert := &x509.Certificate{SerialNumber: big.NewInt(serial), NotBefore: now, NotAfter: expiry}
		der, err := x509.CreateCertificate(rand.Reader, cert, cert, publicKey, privateKey)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0600))
	}
	originalExpiry := now.Add(24 * time.Hour)
	writeCertificate(1, originalExpiry)

	labels := []string{"127.0.0.1:0", "mux-server", t.Name()}
	_, err = NewMuxReceiverProvider(t.Context(), t.Name(), nil, 1, config.TCPTLSInfo{
		ConnectionString: labels[0],
		TLSConfig: encryption.TLSConfig{
			CertificatePath:    certPath,
			KeyPath:            keyPath,
			SkipCAVerification: true,
		},
	}, labels, log.NewTestLogger())
	require.NoError(t, err)
	gauge := metrics.MuxServerCertificateExpiration.WithLabelValues(labels...)
	require.Equal(t, float64(originalExpiry.Unix()), testutil.ToFloat64(gauge))

	writeCertificate(2, now.Add(90*24*time.Hour))
	require.Equal(t, float64(originalExpiry.Unix()), testutil.ToFloat64(gauge))
}
