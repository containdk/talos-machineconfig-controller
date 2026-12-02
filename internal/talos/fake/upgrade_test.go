package fake

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/containdk/talos-machineconfig-controller/internal/talos"
)

const installer = "factory.talos.dev/installer/abc:v1.14.7"

func TestUpgrade(t *testing.T) {
	t.Run("boots the installed version on the next reboot", func(t *testing.T) {
		f := New()
		n := HealthyNode([]byte("cfg"))
		n.Version, n.BootID = "v1.14.5", "boot-0"
		f.AddNode("w1", n)
		c := newClient(t, f)

		require.ErrorContains(t, c.Upgrade(t.Context(), "w1", installer), "not found", "the upgrade does not pull")
		require.NoError(t, c.PullImage(t.Context(), "w1", installer))
		require.NoError(t, c.Upgrade(t.Context(), "w1", installer))
		v, err := c.Version(t.Context(), "w1")
		require.NoError(t, err)
		assert.Equal(t, "v1.14.5", v, "no reboot yet")

		require.NoError(t, c.Reboot(t.Context(), "w1"))
		require.NoError(t, f.CompleteReboot("w1"))
		v, err = c.Version(t.Context(), "w1")
		require.NoError(t, err)
		assert.Equal(t, "v1.14.7", v)

		ops := f.OpsFor(MethodUpgrade)
		require.Len(t, ops, 2)
		assert.Equal(t, installer, string(ops[1].Config))
	})
	t.Run("a non-zero exit code", func(t *testing.T) {
		f := New()
		n := HealthyNode([]byte("cfg"))
		n.UpgradeExitCode = 1
		f.AddNode("w1", n)
		c := newClient(t, f)
		require.NoError(t, c.PullImage(t.Context(), "w1", installer))
		assert.ErrorIs(t, c.Upgrade(t.Context(), "w1", installer), talos.ErrUpgradeFailed)
	})
	t.Run("a node that falls back boots its old version", func(t *testing.T) {
		f := New()
		n := HealthyNode([]byte("cfg"))
		n.Version, n.FallBack = "v1.14.5", true
		f.AddNode("w1", n)
		c := newClient(t, f)
		require.NoError(t, c.PullImage(t.Context(), "w1", installer))
		require.NoError(t, c.Upgrade(t.Context(), "w1", installer))
		require.NoError(t, c.Reboot(t.Context(), "w1"))
		require.NoError(t, f.CompleteReboot("w1"))
		got, ok := f.Node("w1")
		require.True(t, ok)
		assert.Equal(t, "v1.14.5", got.Version)
	})
}
