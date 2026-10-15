package machineconfig

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"strings"
	"testing"

	"github.com/neticdk/go-stdlib/assert"
	"github.com/neticdk/go-stdlib/require"
	"github.com/siderolabs/talos/pkg/machinery/config"
)

func TestPlaceholderSecretsIsAValidBundle(t *testing.T) {
	b, err := loadBundle(PlaceholderSecrets())
	require.NoError(t, err)
	require.NoError(t, b.Validate(config.TalosVersionCurrent))
	assert.Contains(t, string(PlaceholderSecrets()), "never used on a node")
}

func TestComposeIsDeterministic(t *testing.T) {
	for _, contract := range testContracts {
		for _, role := range []Role{RoleControlPlane, RoleWorker} {
			t.Run(contract+"/"+string(role), func(t *testing.T) {
				opts := composeOpts(role, contract, PlaceholderSecrets(), testPatches)
				first, err := Compose(opts)
				require.NoError(t, err)
				second, err := Compose(opts)
				require.NoError(t, err)
				assert.Equal(t, string(first), string(second))

				tok1, err := Tokenize(first)
				require.NoError(t, err)
				tok2, err := Tokenize(second)
				require.NoError(t, err)
				assert.Equal(t, string(tok1), string(tok2))
			})
		}
	}
}

// The property the pipeline relies on: composing from the placeholder bundle
// and resolving with the real secrets gives the configuration bob would have
// composed from the real secrets directly.
func TestResolveOfPlaceholderCompositionMatchesRealComposition(t *testing.T) {
	realSecrets := testRealBundle(t)
	tests := []struct {
		name    string
		patches [][]byte
	}{
		{name: "no patches"},
		{name: "patches with bootstrap secrets", patches: testPatches},
	}
	for _, contract := range testContracts {
		for _, role := range []Role{RoleControlPlane, RoleWorker} {
			for _, tt := range tests {
				t.Run(fmt.Sprintf("%s/%s/%s", contract, role, tt.name), func(t *testing.T) {
					placeholder, err := Compose(composeOpts(role, contract, PlaceholderSecrets(), tt.patches))
					require.NoError(t, err)
					tokenized, err := Tokenize(placeholder)
					require.NoError(t, err)
					resolved, err := Resolve(tokenized, Secrets{TalosSecrets: realSecrets, BootstrapSecrets: testBootstrapSecrets})
					require.NoError(t, err)

					direct, err := Compose(composeOpts(role, contract, realSecrets, substitutePatches(t, tt.patches)))
					require.NoError(t, err)

					got, err := Digest(resolved)
					require.NoError(t, err)
					want, err := Digest(direct)
					require.NoError(t, err)
					assert.Equal(t, want, got)
					assert.Equal(t, string(direct), string(resolved))
				})
			}
		}
	}
}

// Every value the bundle holds must be gone after tokenization, whatever form
// the generator wrote it in, and the table must not miss a field.
func TestTokenizeLeavesNoBundleValue(t *testing.T) {
	realSecrets := testRealBundle(t)
	leaves := bundleLeaves(t, realSecrets)
	for _, contract := range testContracts {
		for _, role := range []Role{RoleControlPlane, RoleWorker} {
			t.Run(contract+"/"+string(role), func(t *testing.T) {
				composed, err := Compose(composeOpts(role, contract, realSecrets, testPatches))
				require.NoError(t, err)
				tokenized, err := Tokenize(composed)
				require.NoError(t, err)
				out := string(tokenized)

				for path, v := range leaves {
					assert.NotContains(t, out, v, "bundle value %s", path)
					for _, line := range pemBodyLines(v) {
						assert.NotContains(t, out, line, "PEM line of bundle value %s", path)
					}
				}
				for _, bad := range []string{"PRIVATE KEY", "BEGIN CERTIFICATE"} {
					assert.NotContains(t, out, bad)
				}
				assert.Contains(t, out, "${bootstrap-secret:ext.token}")
			})
		}
	}
}

// pemBodyLines returns the base64 body lines of a bundle value holding base64 PEM.
func pemBodyLines(v string) []string {
	pem, err := base64.StdEncoding.DecodeString(v)
	if err != nil || !bytes.HasPrefix(pem, []byte("-----BEGIN")) {
		return nil
	}
	var out []string
	for line := range strings.SplitSeq(string(pem), "\n") {
		if line != "" && !strings.HasPrefix(line, "-----") {
			out = append(out, line)
		}
	}
	return out
}

func TestTokenizeIsIdempotent(t *testing.T) {
	composed, err := Compose(composeOpts(RoleControlPlane, "v1.14", PlaceholderSecrets(), testPatches))
	require.NoError(t, err)
	once, err := Tokenize(composed)
	require.NoError(t, err)
	twice, err := Tokenize(once)
	require.NoError(t, err)
	assert.Equal(t, string(once), string(twice))
}

func TestComposeRejectsBadInput(t *testing.T) {
	valid := composeOpts(RoleWorker, "v1.14", PlaceholderSecrets(), nil)
	tests := []struct {
		name   string
		modify func(*ComposeOptions)
		want   string
	}{
		{name: "http endpoint", modify: func(o *ComposeOptions) { o.Endpoint = "http://10.0.0.1:6443" }, want: "https://"},
		{name: "unknown role", modify: func(o *ComposeOptions) { o.Role = "etcd" }, want: "unknown role"},
		{name: "no talos version", modify: func(o *ComposeOptions) { o.TalosVersion = "" }, want: "talos version"},
		{name: "bad talos version", modify: func(o *ComposeOptions) { o.TalosVersion = "latest" }, want: "talos version"},
		{name: "no bundle", modify: func(o *ComposeOptions) { o.SecretsBundle = nil }, want: "bundle"},
		{name: "incomplete bundle", modify: func(o *ComposeOptions) { o.SecretsBundle = []byte("cluster: {}\n") }, want: "secrets bundle"},
		{name: "unparsable patch", modify: func(o *ComposeOptions) { o.Patches = [][]byte{[]byte("machine: [")} }, want: "patch 1"},
		{
			name:   "patch that fails validation",
			modify: func(o *ComposeOptions) { o.Patches = [][]byte{[]byte("machine:\n  type: nonsense\n")} },
			want:   "validating",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts := valid
			tt.modify(&opts)
			_, err := Compose(opts)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}

func TestDigest(t *testing.T) {
	composed, err := Compose(composeOpts(RoleWorker, "v1.14", PlaceholderSecrets(), nil))
	require.NoError(t, err)
	other, err := Compose(composeOpts(RoleWorker, "v1.14", PlaceholderSecrets(), testPatchesResolved(t)))
	require.NoError(t, err)

	// The same configuration with comments, another indentation and a leading separator.
	docs, err := decodeDocs(composed)
	require.NoError(t, err)
	docs[0].HeadComment = "a comment"
	var reencoded bytes.Buffer
	reencoded.WriteString("---\n")
	b, err := encodeDocs(docs)
	require.NoError(t, err)
	reencoded.Write(b)

	base, err := Digest(composed)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(base, "sha256:"))
	assert.Equal(t, 71, len(base))

	same, err := Digest(reencoded.Bytes())
	require.NoError(t, err)
	assert.Equal(t, base, same)

	different, err := Digest(other)
	require.NoError(t, err)
	assert.NotEqual(t, base, different)

	_, err = Digest([]byte("machine: ["))
	require.Error(t, err)
}

func testPatchesResolved(t *testing.T) [][]byte {
	t.Helper()
	return substitutePatches(t, testPatches)
}
