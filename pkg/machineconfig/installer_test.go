package machineconfig

import (
	"strings"
	"testing"

	"github.com/siderolabs/talos/pkg/machinery/version"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInstallerImage(t *testing.T) {
	composed, err := Compose(composeOpts(RoleWorker, "v1.14", testRealBundle(t), testPatchesResolved(t)))
	require.NoError(t, err)
	base := string(composed)
	tag := ":" + version.Tag
	require.Contains(t, base, tag)

	tests := []struct {
		name string
		cfg  string
		want string
	}{
		{name: "the unattended install document", cfg: base, want: "factory.talos.dev/metal-installer/376567988ad370138ad8b2698212367b8edcb69b5fd68c80be1f2ec7d603b4ba" + tag},
		{
			name: "machine.install of the v1alpha1 document wins when its tag names a version",
			cfg:  strings.Replace(base, "machine:\n", "machine:\n    install:\n        image: ghcr.io/example/installer:v1.14.3\n", 1),
			want: "ghcr.io/example/installer:v1.14.3",
		},
		{name: "no version in the tag", cfg: strings.ReplaceAll(base, tag, ":latest"), want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := InstallerImage([]byte(tt.cfg))
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}
