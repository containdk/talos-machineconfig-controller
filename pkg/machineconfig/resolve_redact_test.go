package machineconfig

import (
	"strings"
	"testing"

	"github.com/neticdk/go-stdlib/assert"
	"github.com/neticdk/go-stdlib/require"
)

func TestResolveInvalidNamesTheBootstrapSecretOnly(t *testing.T) {
	composed, err := Compose(composeOpts(RoleWorker, "v1.12", PlaceholderSecrets(), testPatches))
	require.NoError(t, err)
	legacy, err := Tokenize(composed)
	require.NoError(t, err)
	bad := strings.Replace(string(legacy), "dnsDomain: cluster.local", "dnsDomain: ${bootstrap-secret:ext.token}..invalid", 1)

	_, err = Resolve([]byte(bad), Secrets{TalosSecrets: testRealBundle(t), BootstrapSecrets: testBootstrapSecrets})
	require.ErrorIs(t, err, ErrResolvedInvalid)
	assert.Contains(t, err.Error(), "ext.token")
	assert.NotContains(t, err.Error(), "plain-token-value")
}
