//go:build e2e

package e2e

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
	"github.com/containdk/talos-machineconfig-controller/pkg/machineconfig"
)

// upgradeTarget is the Talos version the upgrade scenario moves the workers
// to. The cluster runs the talosctl version CI installs, an older patch of
// the same minor.
var upgradeTarget = getenv("E2E_UPGRADE_TO", "v1.14.7")

var versionTag = regexp.MustCompile(`:v\d+\.\d+\.\d+[^/]*$`)

// upgradePatch returns rebootChange plus a patch that points the installer of
// the adopted configurations at target, keeping their repository and
// schematic, as a site does when it bumps the Talos version in Git.
func upgradePatch(t *testing.T, target string) string {
	t.Helper()
	next, unattended := installerTarget(t, target)
	// One v1alpha1 patch document carries both machine fields.
	if !unattended {
		return liveChange + fmt.Sprintf("---\nmachine:\n  env:\n    E2E_MARKER: reboot\n  install:\n    image: %s\n", next)
	}
	return rebootChange + "---\n" + unattendedInstaller(next)
}

// installerPatch returns a patch that changes only the installer to target,
// which needs a Talos upgrade and nothing else.
func installerPatch(t *testing.T, target string) string {
	t.Helper()
	next, unattended := installerTarget(t, target)
	if !unattended {
		return fmt.Sprintf("machine:\n  install:\n    image: %s\n", next)
	}
	return unattendedInstaller(next)
}

func unattendedInstaller(image string) string {
	return fmt.Sprintf("apiVersion: v1alpha1\nkind: UnattendedInstallConfig\ninstaller:\n  image: %s\n", image)
}

// installerTarget returns the installer the adopted configurations name with
// its tag moved to target and pinned by digest, and whether the patch has to
// go into an UnattendedInstallConfig rather than machine.install.
func installerTarget(t *testing.T, target string) (string, bool) {
	t.Helper()
	var image string
	for _, n := range env.nodes {
		img, err := machineconfig.InstallerImage(env.adopted[n.Name])
		require.NoError(t, err)
		require.NotEmpty(t, img, "node %s names no versioned installer image", n.Name)
		if image == "" {
			image = img
		}
		require.Equal(t, image, img, "the nodes name different installers")
	}
	tagged := versionTag.ReplaceAllString(image, ":"+target)
	require.NotEqual(t, image, tagged, "installer %s already names %s", image, target)
	next := tagged + "@" + installerDigest(t, tagged)
	t.Logf("installer %s becomes %s", image, next)

	// The patch goes where the adopted configuration names the image. Talos
	// 1.14 rejects machine.install beside an UnattendedInstallConfig, so that
	// document wins whenever the configuration has one.
	unattended, v1alpha1Image := false, false
	for _, n := range env.nodes {
		adopted := string(env.adopted[n.Name])
		if strings.Contains(adopted, "kind: UnattendedInstallConfig") {
			unattended = true
		}
		if strings.Contains(adopted, "        image: "+image) {
			v1alpha1Image = true
		}
	}
	t.Logf("adopted configuration: UnattendedInstallConfig=%t, machine.install.image=%t", unattended, v1alpha1Image)
	return next, unattended || !v1alpha1Image
}

// installerDigest returns the digest the upgrade's installer is pinned to,
// as a site renders <repository>:<tag>@<digest>: E2E_UPGRADE_DIGEST when set,
// else the digest the registry serves for the tagged image. The controller
// refuses to upgrade to an installer without one.
func installerDigest(t *testing.T, tagged string) string {
	t.Helper()
	if d := getenv("E2E_UPGRADE_DIGEST", ""); d != "" {
		return d
	}
	ref, err := name.ParseReference(tagged)
	require.NoError(t, err)
	// Anonymous, as the nodes pull it. The digest is the one the tag resolves
	// to, an index for a multi-platform installer, which Talos pulls by.
	desc, err := remote.Head(ref, remote.WithContext(t.Context()))
	require.NoError(t, err, "resolving the digest of %s; set E2E_UPGRADE_DIGEST to skip the lookup", tagged)
	return desc.Digest.String()
}

// testTalosUpgrade upgrades the workers from the cluster's Talos patch to
// upgradeTarget. The rollout before it paused on the control plane, and a
// rollout pins its revision, so the set is replaced, as an operator would
// after rebooting that node by hand.
func testTalosUpgrade(t *testing.T) {
	ctx := t.Context()
	workers, cp := env.workers(), env.controlPlane()
	from := osImage(t, cp.Name)
	require.NotContains(t, from, upgradeTarget, "the cluster already runs %s", upgradeTarget)

	old := getSet(t)
	require.NoError(t, env.kube.Delete(ctx, old))
	require.Eventually(t, func() bool {
		err := env.kube.Get(ctx, types.NamespacedName{Namespace: controllerNamespace, Name: objectName}, &v1alpha1.MachineConfigSet{})
		return apierrors.IsNotFound(err)
	}, 2*time.Minute, 2*time.Second, "the old MachineConfigSet is gone")

	// The workers already run rebootChange; with the installer bumped,
	// they need the upgrade only. The control plane needs both and pauses.
	_, err := env.publish(ctx, upgradePatch(t, upgradeTarget))
	require.NoError(t, err)

	set := &v1alpha1.MachineConfigSet{}
	set.Name, set.Namespace = objectName, controllerNamespace
	set.Spec = old.Spec
	set.Spec.Mode = v1alpha1.ModeReconcile
	set.Spec.Rollout.ApprovedReboot = nil
	set.Spec.Rollout.TalosUpgrade = v1alpha1.TalosUpgradeController
	require.NoError(t, env.kube.Create(ctx, set))

	boots := map[string]string{}
	for _, n := range env.nodes {
		boots[n.Name] = bootID(t, n.Name)
	}

	// The installers are pulled on every node before the approval is asked
	// for, so a bad image shows before anyone approves.
	set = waitForSet(t, 15*time.Minute, "a worker awaits approval for the upgrade", func(s *v1alpha1.MachineConfigSet) bool {
		for _, w := range workers {
			n := nodeStatus(s, w.Name)
			if n != nil && n.Phase == v1alpha1.NodeAwaitingApproval && strings.Contains(n.Message, "Talos upgrade") {
				return true
			}
		}
		return false
	})
	for _, n := range env.nodes {
		st := nodeStatus(set, n.Name)
		require.NotNil(t, st, n.Name)
		require.NotNil(t, st.Upgrade, "%s plans an upgrade", n.Name)
		assert.True(t, st.Upgrade.Pulled, "%s pulled the installer", n.Name)
		assert.Equal(t, upgradeTarget, st.Upgrade.To)
	}
	for _, n := range env.nodes {
		assert.Equal(t, boots[n.Name], bootID(t, n.Name), "%s rebooted without an approval", n.Name)
		assert.False(t, nodeUnschedulable(t, n.Name), "%s cordoned without an approval", n.Name)
	}

	approve(t, set.Status.Rollout.Digest)

	set = waitForSet(t, 45*time.Minute, "both workers upgraded and the control plane paused", func(s *v1alpha1.MachineConfigSet) bool {
		c := nodeStatus(s, cp.Name)
		if c == nil || c.Phase != v1alpha1.NodePaused {
			return false
		}
		for _, w := range workers {
			n := nodeStatus(s, w.Name)
			if n == nil || (n.Phase != v1alpha1.NodeCompleted && n.Phase != v1alpha1.NodeInSync) {
				return false
			}
		}
		return true
	})
	for _, w := range workers {
		assert.Contains(t, osImage(t, w.Name), upgradeTarget, "%s OS image", w.Name)
		assert.NotEqual(t, boots[w.Name], bootID(t, w.Name), "%s boot ID", w.Name)
		assert.False(t, nodeUnschedulable(t, w.Name), "%s still cordoned", w.Name)
		v, err := env.talosctl(ctx, "-n", w.IP, "version", "--short")
		require.NoError(t, err)
		_, server, _ := strings.Cut(v, "Server:")
		assert.Contains(t, server, upgradeTarget, "%s talosctl version", w.Name)
		active, err := env.machineConfig(ctx, w, "v1alpha1")
		require.NoError(t, err)
		assert.Contains(t, string(active), ":"+upgradeTarget, "%s applied the configuration for %s", w.Name, upgradeTarget)
	}
	assert.Equal(t, boots[cp.Name], bootID(t, cp.Name), "control plane boot ID")
	assert.Equal(t, from, osImage(t, cp.Name), "control plane OS image")
	assert.Contains(t, nodeStatus(set, cp.Name).Message, "never reboots the node it runs on")
}

func osImage(t *testing.T, name string) string {
	t.Helper()
	return kubeNode(t, name).Status.NodeInfo.OSImage
}
