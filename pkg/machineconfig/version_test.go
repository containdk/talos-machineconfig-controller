package machineconfig

import (
	"strings"
	"testing"

	"github.com/neticdk/go-stdlib/assert"
	"github.com/neticdk/go-stdlib/require"
)

func TestTalosVersion(t *testing.T) {
	composed, err := Compose(composeOpts(RoleWorker, "v1.14", testRealBundle(t), testPatchesResolved(t)))
	require.NoError(t, err)
	base := string(composed)
	require.Contains(t, base, ":v1.14.1")
	// The 1.14 contract puts the installer image in UnattendedInstallConfig,
	// not machine.install, so this is the document the version comes from.
	require.Contains(t, base, "kind: UnattendedInstallConfig")
	require.NotContains(t, base, "install:")

	tests := []struct {
		name string
		cfg  string
		want string
	}{
		{name: "installer image tag of the unattended install document", cfg: base, want: "v1.14.1"},
		{
			name: "site build suffix is dropped",
			cfg:  strings.ReplaceAll(base, ":v1.14.1", ":v1.13.5-1"),
			want: "v1.13.5",
		},
		{
			name: "machine.install of the v1alpha1 document wins when present",
			cfg: strings.Replace(strings.ReplaceAll(base, ":v1.14.1", ":latest"),
				"machine:\n", "machine:\n    install:\n        image: ghcr.io/example/installer:v1.14.3\n", 1),
			want: "v1.14.3",
		},
		{name: "no version in the tag", cfg: strings.ReplaceAll(base, ":v1.14.1", ":latest"), want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := TalosVersion([]byte(tt.cfg))
			require.NoError(t, err)
			assert.Equal(t, got, tt.want)
		})
	}

	_, err = TalosVersion([]byte("not: [valid"))
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "valid")
}
