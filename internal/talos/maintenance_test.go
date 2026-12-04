package talos

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// selfSigned is a server certificate no talosconfig CA signed, as a node in
// maintenance mode presents.
func selfSigned(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "maintenance"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// The probe must never hand the cluster's client certificate to a server it
// has not verified.
func TestMaintenanceModeSendsNoClientCertificate(t *testing.T) {
	l, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{selfSigned(t)},
		ClientAuth:   tls.RequestClientCert,
		NextProtos:   []string{"h2"},
		MinVersion:   tls.VersionTLS12,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })

	peerCerts := make(chan int, 1)
	go func() {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		tc, ok := conn.(*tls.Conn)
		if !ok || tc.Handshake() != nil {
			return
		}
		peerCerts <- len(tc.ConnectionState().PeerCertificates)
	}()

	c, err := NewFactory(WithCallTimeout(5*time.Second)).New(t.Context(), talosconfig("a", map[string]pki{"a": newPKI(t)}), "")
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })

	maint, err := c.MaintenanceMode(t.Context(), l.Addr().String())

	require.Error(t, err, "the test server speaks no gRPC")
	assert.False(t, maint)
	select {
	case n := <-peerCerts:
		assert.Zero(t, n, "the probe presented a client certificate")
	case <-time.After(5 * time.Second):
		t.Fatal("the probe never completed a TLS handshake with an unverified server")
	}
}
