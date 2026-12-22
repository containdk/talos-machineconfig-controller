package machineconfig

import (
	"strings"
	"testing"

	"github.com/siderolabs/talos/pkg/machinery/version"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTalosVersion(t *testing.T) {
	composed, err := Compose(composeOpts(RoleWorker, "v1.14", testRealBundle(t), testPatchesResolved(t)))
	require.NoError(t, err)
	base := string(composed)
	// Compose tags the default installer with the machinery module's own
	// release, so the expected tag moves with every machinery update.
	tag := ":" + version.Tag
	require.Contains(t, base, tag)
	// The 1.14 contract puts the installer image in UnattendedInstallConfig,
	// not machine.install, so this is the document the version comes from.
	require.Contains(t, base, "kind: UnattendedInstallConfig")
	require.NotContains(t, base, "install:")

	tests := []struct {
		name string
		cfg  string
		want string
	}{
		{name: "installer image tag of the unattended install document", cfg: base, want: version.Tag},
		{
			name: "site build suffix is dropped",
			cfg:  strings.ReplaceAll(base, tag, ":v1.13.5-1"),
			want: "v1.13.5",
		},
		{
			name: "pre-release suffix is part of the version",
			cfg:  strings.ReplaceAll(base, tag, ":v1.15.0-rc.0@sha256:"+strings.Repeat("a", 64)),
			want: "v1.15.0-rc.0",
		},
		{
			name: "machine.install of the v1alpha1 document wins when present",
			cfg: strings.Replace(strings.ReplaceAll(base, tag, ":latest"),
				"machine:\n", "machine:\n    install:\n        image: ghcr.io/example/installer:v1.14.3\n", 1),
			want: "v1.14.3",
		},
		{name: "no version in the tag", cfg: strings.ReplaceAll(base, tag, ":latest"), want: ""},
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
