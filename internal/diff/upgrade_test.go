package diff

import (
	"testing"

	"github.com/siderolabs/talos/pkg/machinery/config/encoder"
	"github.com/siderolabs/talos/pkg/machinery/config/machine"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCompareInstallerUpgrade(t *testing.T) {
	base := encode(t, generated(t, machine.TypeWorker), encoder.CommentsDisabled)
	install := func(image string) []byte {
		return machineField(t, base, "    install:\n        image: "+image+"\n")
	}
	unattended := func(image string) []byte {
		return append(append([]byte{}, base...), []byte("---\napiVersion: v1alpha1\nkind: UnattendedInstallConfig\ninstaller:\n    image: "+image+"\n")...)
	}

	tests := []struct {
		name    string
		desired []byte
		actual  []byte
		want    []Change
	}{
		{
			name:    "a newer tag is an upgrade",
			desired: install("factory.talos.dev/installer/abc:v1.14.7"),
			actual:  install("factory.talos.dev/installer/abc:v1.14.5"),
			want:    []Change{{Path: "machine.install.image", Class: Upgrade}},
		},
		{
			name:    "an older tag is an upgrade too; the rollout refuses the downgrade",
			desired: install("factory.talos.dev/installer/abc:v1.14.5"),
			actual:  install("factory.talos.dev/installer/abc:v1.14.7"),
			want:    []Change{{Path: "machine.install.image", Class: Upgrade}},
		},
		{
			name:    "a site build suffix of the same version is ignored",
			desired: install("factory.talos.dev/installer/abc:v1.14.7-1"),
			actual:  install("factory.talos.dev/installer/abc:v1.14.7"),
			want:    []Change{{Path: "machine.install.image", Class: Ignored}},
		},
		{
			name:    "another repository of the same version is ignored",
			desired: install("factory.talos.dev/installer/def:v1.14.7"),
			actual:  install("factory.talos.dev/installer/abc:v1.14.7"),
			want:    []Change{{Path: "machine.install.image", Class: Ignored}},
		},
		{
			name:    "a tag without a version is ignored",
			desired: install("factory.talos.dev/installer/abc:latest"),
			actual:  install("factory.talos.dev/installer/abc:v1.14.7"),
			want:    []Change{{Path: "machine.install.image", Class: Ignored}},
		},
		{
			name:    "the unattended install document",
			desired: unattended("factory.talos.dev/installer/abc:v1.14.7"),
			actual:  unattended("factory.talos.dev/installer/abc:v1.14.5"),
			want:    []Change{{Path: "UnattendedInstallConfig/installer.image", Class: Upgrade}},
		},
		{
			name:    "an added unattended install document with a version",
			desired: unattended("factory.talos.dev/installer/abc:v1.14.7"),
			actual:  base,
			want:    []Change{{Path: "UnattendedInstallConfig", Class: Upgrade}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := Compare(tt.desired, tt.actual)
			require.NoError(t, err)
			assert.Equal(t, tt.want, res.Changes)
			assert.False(t, res.RequiresReboot(), "an upgrade is not a reboot-class change")
			assert.Equal(t, tt.want[0].Class == Upgrade, res.RequiresUpgrade())
		})
	}
}

func TestWorstRanksUpgradeAboveReboot(t *testing.T) {
	assert.Equal(t, Upgrade, worst(Reboot, Upgrade))
	assert.Equal(t, Upgrade, worst(Upgrade, Live))
}
