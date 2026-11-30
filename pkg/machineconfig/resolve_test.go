package machineconfig

import (
	"strings"
	"testing"

	"github.com/neticdk/go-stdlib/assert"
	"github.com/neticdk/go-stdlib/require"
)

func tokenizedWorker(t *testing.T) string { return tokenized(t, RoleWorker) }

func tokenizedControlPlane(t *testing.T) string { return tokenized(t, RoleControlPlane) }

func tokenized(t *testing.T, role Role) string {
	t.Helper()
	composed, err := Compose(composeOpts(role, "v1.14", PlaceholderSecrets(), testPatches))
	require.NoError(t, err)
	tokenized, err := Tokenize(composed)
	require.NoError(t, err)
	return string(tokenized)
}

func TestResolveFailsOnAnUnresolvedToken(t *testing.T) {
	realSecrets := testRealBundle(t)
	base := tokenizedWorker(t)
	withoutTrustd := strings.Replace(string(realSecrets), "trustdinfo:", "trustdinfo: {}\nunused:", 1)

	tests := []struct {
		name      string
		tokenized string
		secrets   Secrets
		wantToken string
	}{
		{
			name:      "missing bootstrap secret",
			tokenized: base,
			secrets:   Secrets{TalosSecrets: realSecrets, BootstrapSecrets: []byte("ext:\n  token: x\n")},
			wantToken: "${bootstrap-secret:registry.password}",
		},
		{
			name:      "no bootstrap secrets at all",
			tokenized: base,
			secrets:   Secrets{TalosSecrets: realSecrets},
			wantToken: "${bootstrap-secret:ext.token}",
		},
		{
			name:      "bundle without the value",
			tokenized: base,
			secrets:   Secrets{TalosSecrets: []byte(withoutTrustd), BootstrapSecrets: testBootstrapSecrets},
			wantToken: "${talos-secret:trustdinfo.token}",
		},
		{
			// Such a bundle composes a different KubeEtcdEncryptionConfig, which
			// tokens cannot express, so it must fail rather than resolve.
			name:      "bundle with an AES-CBC instead of a secretbox secret",
			tokenized: tokenizedControlPlane(t),
			secrets: Secrets{
				TalosSecrets:     []byte(strings.Replace(string(realSecrets), "secretboxencryptionsecret", "aescbcencryptionsecret", 1)),
				BootstrapSecrets: testBootstrapSecrets,
			},
			wantToken: "${talos-secret:secrets.secretboxencryptionsecret}",
		},
		{
			name:      "talos-secret token outside a secret field",
			tokenized: strings.Replace(base, "hostname: node-1", "hostname: ${talos-secret:cluster.id}", 1),
			secrets:   Secrets{TalosSecrets: realSecrets, BootstrapSecrets: testBootstrapSecrets},
			wantToken: "${talos-secret:cluster.id}",
		},
		{
			name:      "malformed bootstrap token",
			tokenized: strings.Replace(base, "hostname: node-1", "hostname: ${bootstrap-secret:nogroup}", 1),
			secrets:   Secrets{TalosSecrets: realSecrets, BootstrapSecrets: testBootstrapSecrets},
			wantToken: "${bootstrap-secret:nogroup}",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Resolve([]byte(tt.tokenized), tt.secrets)
			require.ErrorIs(t, err, ErrUnresolvedToken)
			assert.Contains(t, err.Error(), tt.wantToken)
		})
	}
}

// Error messages must never carry a secret value.
func TestResolveErrorsCarryNoSecret(t *testing.T) {
	realSecrets := testRealBundle(t)
	leaves := bundleLeaves(t, realSecrets)
	base := tokenizedWorker(t)
	// The v1alpha1 validator quotes cluster.network.dnsDomain when it rejects it.
	// Only the legacy contract carries the domain in that document.
	legacyComposed, err := Compose(composeOpts(RoleWorker, "v1.12", PlaceholderSecrets(), testPatches))
	require.NoError(t, err)
	legacy, err := Tokenize(legacyComposed)
	require.NoError(t, err)
	require.Contains(t, string(legacy), "dnsDomain: cluster.local")

	tests := []struct {
		name      string
		tokenized string
		secrets   Secrets
	}{
		{
			name:      "invalid value after resolution",
			tokenized: strings.Replace(base, "endpoint: https://10.0.0.10:6443", "endpoint: ${bootstrap-secret:ext.token}", 1),
			secrets:   Secrets{TalosSecrets: realSecrets, BootstrapSecrets: testBootstrapSecrets},
		},
		{
			name:      "invalid DNS domain from a bootstrap secret",
			tokenized: strings.Replace(string(legacy), "dnsDomain: cluster.local", "dnsDomain: ${bootstrap-secret:ext.token}..invalid", 1),
			secrets:   Secrets{TalosSecrets: realSecrets, BootstrapSecrets: testBootstrapSecrets},
		},
		{
			name:      "token placed in a typed field",
			tokenized: strings.Replace(base, "kind: KubePrismConfig\nport: 7445", "kind: KubePrismConfig\nport: ${bootstrap-secret:ext.token}", 1),
			secrets:   Secrets{TalosSecrets: realSecrets, BootstrapSecrets: testBootstrapSecrets},
		},
		{
			name:      "unparsable bootstrap secrets",
			tokenized: base,
			secrets:   Secrets{TalosSecrets: realSecrets, BootstrapSecrets: []byte("ext: [plain-token-value")},
		},
		{
			name:      "unparsable bundle",
			tokenized: base,
			secrets:   Secrets{TalosSecrets: append([]byte("x: [\n"), realSecrets...)},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Resolve([]byte(tt.tokenized), tt.secrets)
			require.Error(t, err)
			for path, v := range leaves {
				assert.NotContains(t, err.Error(), v, "bundle value %s", path)
			}
			assert.NotContains(t, err.Error(), "plain-token-value")
			assert.NotContains(t, err.Error(), "s3cr3t")
		})
	}
}

func TestResolveSubstitutesBootstrapSecretsAsData(t *testing.T) {
	resolved, err := Resolve([]byte(tokenizedWorker(t)), Secrets{TalosSecrets: testRealBundle(t), BootstrapSecrets: testBootstrapSecrets})
	require.NoError(t, err)
	out := string(resolved)
	assert.Contains(t, out, "TOKEN=plain-token-value")
	// A value with YAML syntax stays one string and does not change the structure.
	assert.Contains(t, out, "PASSWORD=s3cr3t: with - yaml {chars}")
	assert.NotContains(t, out, "${")
}

// A configuration kept in Git with its secrets in clear has no tokens. It
// resolves to the same configuration as its tokenized form and needs no
// bootstrap secrets.
func TestResolveAcceptsAConfigurationWithoutTokens(t *testing.T) {
	bundle := testRealBundle(t)
	for _, contract := range testContracts {
		for _, role := range []Role{RoleControlPlane, RoleWorker} {
			t.Run(contract+"/"+string(role), func(t *testing.T) {
				plain, err := Compose(composeOpts(role, contract, bundle, nil))
				require.NoError(t, err)
				require.False(t, strings.Contains(string(plain), "${"), "the composed configuration has tokens")

				fromPlain, err := Resolve(plain, Secrets{TalosSecrets: bundle})
				require.NoError(t, err)
				tokenized, err := Tokenize(plain)
				require.NoError(t, err)
				fromTokens, err := Resolve(tokenized, Secrets{TalosSecrets: bundle})
				require.NoError(t, err)
				assert.Equal(t, string(fromPlain), string(fromTokens))
			})
		}
	}
}
