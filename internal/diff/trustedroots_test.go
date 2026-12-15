package diff

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/config/encoder"
	"github.com/siderolabs/talos/pkg/machinery/config/machine"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// selfSigned returns a new CA certificate as PEM.
func selfSigned(t *testing.T, cn string) string {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             time.Unix(0, 0),
		NotAfter:              time.Unix(0, 0).Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)

	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

// withRoots appends one TrustedRootsConfig document per name and PEM content.
func withRoots(base []byte, docs ...[2]string) []byte {
	out := string(base)
	for _, d := range docs {
		out += "---\napiVersion: v1alpha1\nkind: TrustedRootsConfig\nname: " + d[0] + "\ncertificates: |\n"
		for _, line := range strings.Split(strings.TrimRight(d[1], "\n"), "\n") {
			out += "    " + line + "\n"
		}
	}

	return []byte(out)
}

func TestCompareTrustedRoots(t *testing.T) {
	base := encode(t, generated(t, machine.TypeWorker), encoder.CommentsDisabled)
	rsa, ecc, other := selfSigned(t, "rsa"), selfSigned(t, "ecc"), selfSigned(t, "other")

	tests := []struct {
		name    string
		desired []byte
		actual  []byte
		want    []Change
		reboot  bool
	}{
		{
			name:    "renamed documents with the same certificates have no effect",
			desired: withRoots(base, [2]string{"root-ca-rsa", rsa}, [2]string{"root-ca-ecc", ecc}),
			actual:  withRoots(base, [2]string{"cna-root-rsa", rsa}, [2]string{"cna-root-ecc", ecc}),
			want: []Change{
				{Path: "TrustedRootsConfig[cna-root-ecc]", Class: Ignored},
				{Path: "TrustedRootsConfig[cna-root-rsa]", Class: Ignored},
				{Path: "TrustedRootsConfig[root-ca-ecc]", Class: Ignored},
				{Path: "TrustedRootsConfig[root-ca-rsa]", Class: Ignored},
			},
		},
		{
			name:    "certificates split across documents have no effect",
			desired: withRoots(base, [2]string{"rsa", rsa}, [2]string{"ecc", ecc}),
			actual:  withRoots(base, [2]string{"roots", rsa + ecc}),
			want: []Change{
				{Path: "TrustedRootsConfig[ecc]", Class: Ignored},
				{Path: "TrustedRootsConfig[roots]", Class: Ignored},
				{Path: "TrustedRootsConfig[rsa]", Class: Ignored},
			},
		},
		{
			name:    "a replaced certificate needs a reboot",
			desired: withRoots(base, [2]string{"roots", other}),
			actual:  withRoots(base, [2]string{"roots", rsa}),
			want:    []Change{{Path: "TrustedRootsConfig[roots]/certificates", Class: Reboot}},
			reboot:  true,
		},
		{
			name:    "an added certificate needs a reboot",
			desired: withRoots(base, [2]string{"roots", rsa}, [2]string{"more", other}),
			actual:  withRoots(base, [2]string{"roots", rsa}),
			want:    []Change{{Path: "TrustedRootsConfig[more]", Class: Reboot}},
			reboot:  true,
		},
		{
			name:    "a renamed document with another certificate needs a reboot",
			desired: withRoots(base, [2]string{"new", other}),
			actual:  withRoots(base, [2]string{"old", rsa}),
			want: []Change{
				{Path: "TrustedRootsConfig[new]", Class: Reboot},
				{Path: "TrustedRootsConfig[old]", Class: Reboot},
			},
			reboot: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Compare(tt.desired, tt.actual)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got.Changes)
			assert.Equal(t, tt.reboot, got.RequiresReboot())
		})
	}
}
