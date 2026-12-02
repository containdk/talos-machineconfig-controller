package machineconfig

import (
	"testing"

	"github.com/siderolabs/talos/pkg/machinery/config/configpatcher"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Talos machinery before v1.14.7 dropped provisioning.diskSelector when a
// patch named only the installer image, so the merged configuration failed
// strict validation.
func TestUnattendedInstallPatchKeepsDiskSelector(t *testing.T) {
	base := `apiVersion: v1alpha1
kind: UnattendedInstallConfig
installer:
  image: factory.talos.dev/metal-installer/abc:v1.14.5
provisioning:
  diskSelector:
    match: disk.dev_path == "/dev/sda"
  wipe: false
`
	patch := `apiVersion: v1alpha1
kind: UnattendedInstallConfig
installer:
  image: factory.talos.dev/metal-installer/abc:v1.14.7
`
	patches, err := configpatcher.LoadPatches([]string{patch})
	require.NoError(t, err)
	out, err := configpatcher.Apply(configpatcher.WithBytes([]byte(base)), patches)
	require.NoError(t, err)
	got, err := out.Bytes()
	require.NoError(t, err)

	assert.Contains(t, string(got), `disk.dev_path == "/dev/sda"`)
	assert.Contains(t, string(got), "abc:v1.14.7")
}
