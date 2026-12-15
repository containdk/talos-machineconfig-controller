package machineconfig

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The bundle recovered from a running control plane resolves every node's
// tokenized configuration to exactly what the cluster's own bundle gives.
func TestSecretsFromConfigResolvesLikeTheClustersBundle(t *testing.T) {
	realSecrets := testRealBundle(t)
	for _, contract := range testContracts {
		t.Run(contract, func(t *testing.T) {
			running, err := Compose(composeOpts(RoleControlPlane, contract, realSecrets, substitutePatches(t, testPatches)))
			require.NoError(t, err)

			recovered, err := SecretsFromConfig(running)
			require.NoError(t, err)

			for _, role := range []Role{RoleControlPlane, RoleWorker} {
				placeholder, err := Compose(composeOpts(role, contract, PlaceholderSecrets(), testPatches))
				require.NoError(t, err)
				tokenized, err := Tokenize(placeholder)
				require.NoError(t, err)

				want, err := Resolve(tokenized, Secrets{TalosSecrets: realSecrets, BootstrapSecrets: testBootstrapSecrets})
				require.NoError(t, err)
				got, err := Resolve(tokenized, Secrets{TalosSecrets: recovered, BootstrapSecrets: testBootstrapSecrets})
				require.NoError(t, err, role)
				assert.Equal(t, string(want), string(got), role)
			}
		})
	}
}

func TestSecretsFromConfigRefusesAWorker(t *testing.T) {
	for _, contract := range testContracts {
		worker, err := Compose(composeOpts(RoleWorker, contract, testRealBundle(t), nil))
		require.NoError(t, err)
		_, err = SecretsFromConfig(worker)
		assert.ErrorIs(t, err, ErrNotControlPlane, contract)
	}
}

func TestSecretsFromConfigQuotesNothing(t *testing.T) {
	_, err := SecretsFromConfig([]byte("machine: {token: s3cr3t-value\n"))
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "s3cr3t")
}
