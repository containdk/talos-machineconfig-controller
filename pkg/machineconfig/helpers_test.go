package machineconfig

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/neticdk/go-stdlib/require"
	"github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"github.com/siderolabs/talos/pkg/machinery/constants"
	"go.yaml.in/yaml/v4"
)

const (
	testCluster  = "test"
	testEndpoint = "https://10.0.0.10:6443"
)

var testKubernetesVersion = constants.DefaultKubernetesVersion

// testContracts are the current multi-document layout and the legacy layout
// that keeps everything in the v1alpha1 document.
var testContracts = []string{"v1.14", "v1.12"}

var (
	realBundleOnce sync.Once
	realBundle     []byte
	realBundleErr  error
)

// testRealBundle is a freshly generated bundle standing in for a cluster's real
// secrets. It uses the default RSA service account key, as `talosctl gen secrets` does.
func testRealBundle(t *testing.T) []byte {
	t.Helper()
	realBundleOnce.Do(func() {
		var b *secrets.Bundle
		b, realBundleErr = secrets.NewBundle(secrets.NewFixedClock(time.Now()), config.TalosVersionCurrent)
		if realBundleErr != nil {
			return
		}
		realBundle, realBundleErr = yaml.Marshal(b)
	})
	require.NoError(t, realBundleErr)
	return realBundle
}

var testBootstrapSecrets = []byte(`
registry:
  password: "s3cr3t: with - yaml {chars}"
ext:
  token: plain-token-value
`)

// testPatches carry bootstrap-secret tokens in string fields, as the cluster
// type renders them.
var testPatches = [][]byte{
	[]byte(`machine:
  certSANs:
    - node-1.example.net
---
apiVersion: v1alpha1
kind: HostnameConfig
hostname: node-1
auto: off
`),
	[]byte(`apiVersion: v1alpha1
kind: ExtensionServiceConfig
name: example
environment:
  - TOKEN=${bootstrap-secret:ext.token}
  - PASSWORD=${bootstrap-secret:registry.password}
`),
}

// substitutePatches resolves bootstrap-secret tokens in patches the way bob
// does before composing, but on YAML values: bob's textual substitution breaks
// the patch when a secret holds YAML syntax.
func substitutePatches(t *testing.T, patches [][]byte) [][]byte {
	t.Helper()
	bs, err := decodeBootstrapSecrets(testBootstrapSecrets)
	require.NoError(t, err)
	out := make([][]byte, 0, len(patches))
	for _, p := range patches {
		docs, err := decodeDocs(p)
		require.NoError(t, err)
		for _, d := range docs {
			require.NoError(t, walkScalars(d, func(n *yaml.Node) error { return substituteBootstrap(n, bs) }))
		}
		b, err := encodeDocs(docs)
		require.NoError(t, err)
		out = append(out, b)
	}
	return out
}

func composeOpts(role Role, contract string, bundle []byte, patches [][]byte) ComposeOptions {
	return ComposeOptions{
		ClusterName:       testCluster,
		Endpoint:          testEndpoint,
		Role:              role,
		TalosVersion:      contract,
		KubernetesVersion: testKubernetesVersion,
		SecretsBundle:     bundle,
		Patches:           patches,
	}
}

// bundleLeaves returns every non-empty value in a talos-secrets.yaml by path.
func bundleLeaves(t *testing.T, b []byte) map[string]string {
	t.Helper()
	root, err := decodeBundle(b)
	require.NoError(t, err)
	out := map[string]string{}
	var walk func(prefix []string, n *yaml.Node)
	walk = func(prefix []string, n *yaml.Node) {
		switch n.Kind {
		case yaml.MappingNode:
			for i := 0; i+1 < len(n.Content); i += 2 {
				walk(append(prefix, n.Content[i].Value), n.Content[i+1])
			}
		case yaml.ScalarNode:
			if n.Value != "" {
				out[strings.Join(prefix, ".")] = n.Value
			}
		}
	}
	walk(nil, root)
	return out
}
