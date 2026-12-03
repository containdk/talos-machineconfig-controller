package rollout

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
)

const installerDigest = "sha256:4f2b3c1d9e8a7b6c5d4e3f2a1b0c9d8e7f6a5b4c3d2e1f0a9b8c7d6e5f4a3b2c"

// pinnedInstaller is an installer reference as production renders it.
func pinnedInstaller(version string) string {
	return "registry.example:5000/installer:" + version + "@" + installerDigest
}

func TestTalosStepProblem(t *testing.T) {
	tests := []struct {
		name       string
		have, want string
		// wantMessage is "" when the step is allowed.
		wantMessage string
	}{
		{name: "patch", have: "v1.14.5", want: "v1.14.7"},
		{name: "one minor", have: "v1.13.4", want: "v1.14.7"},
		{name: "one minor from the first patch", have: "v1.13.0", want: "v1.14.0"},
		{name: "skips one minor", have: "v1.14.7", want: "v1.16.0", wantMessage: "which skips Talos 1.15; upgrade through each minor release"},
		{name: "skips two minors", have: "v1.12.3", want: "v1.15.1", wantMessage: "which skips Talos 1.13, 1.14;"},
		{name: "skip allowed by Talos's own matrix", have: "v1.12.0", want: "v1.14.0", wantMessage: "which skips Talos 1.13;"},
		{name: "next minor unknown to the matrix", have: "v1.14.7", want: "v1.15.0", wantMessage: "does not know; upgrade the controller first"},
		{name: "next major unknown to the matrix", have: "v1.14.7", want: "v2.0.0", wantMessage: "does not know"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := talosStepProblem(tt.have, tt.want)
			if tt.wantMessage == "" {
				assert.Empty(t, got)
				return
			}
			assert.Contains(t, got, tt.wantMessage)
			assert.Contains(t, got, tt.have)
			assert.Contains(t, got, tt.want)
		})
	}
}

func TestUpgradeRefusedBeforeAnyPull(t *testing.T) {
	tests := []struct {
		name        string
		node        func(*DesiredNode, *Observation)
		wantReason  string
		wantMessage []string
	}{
		{
			name:        "installer without a digest",
			node:        func(dn *DesiredNode, _ *Observation) { dn.Installer = "registry.example:5000/installer:" + talosTo },
			wantReason:  ReasonInstallerNotPinned,
			wantMessage: []string{"registry.example:5000/installer:" + talosTo, "names no digest"},
		},
		{
			name:        "installer with a moving tag",
			node:        func(dn *DesiredNode, _ *Observation) { dn.Installer = "registry.example/installer:latest" },
			wantReason:  ReasonInstallerNotPinned,
			wantMessage: []string{"registry.example/installer:latest"},
		},
		{
			name: "skipped minor",
			node: func(dn *DesiredNode, _ *Observation) {
				dn.TalosVersion, dn.Installer = "v1.16.0", pinnedInstaller("v1.16.0")
			},
			wantReason:  ReasonUnsupportedVersionStep,
			wantMessage: []string{talosFrom, "v1.16.0", "skips Talos 1.15"},
		},
		{
			name: "configuration names a Kubernetes version the target Talos does not support",
			node: func(dn *DesiredNode, _ *Observation) {
				dn.Kubernetes = []ComponentVersion{{Component: ComponentKubelet, Version: "v1.38.0"}}
			},
			wantReason:  ReasonUnsupportedKubernetes,
			wantMessage: []string{"kubelet v1.38.0", "too new", talosTo},
		},
		{
			name:        "node runs a Kubernetes version the target Talos does not support",
			node:        func(_ *DesiredNode, o *Observation) { o.KubeletVersion = "v1.31.4" },
			wantReason:  ReasonUnsupportedKubernetes,
			wantMessage: []string{"the kubelet runs v1.31.4", "too old", talosTo},
		},
		{
			name: "older Talos",
			node: func(dn *DesiredNode, _ *Observation) {
				dn.TalosVersion, dn.Installer = "v1.14.3", pinnedInstaller("v1.14.3")
			},
			wantReason:  ReasonTalosDowngrade,
			wantMessage: []string{"older v1.14.3"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := upgradeInput("w1")
			o := in.Nodes["w1"]
			tt.node(&in.Desired.Nodes[0], &o)
			in.Nodes["w1"] = o
			s := newSim(t, in)
			d := s.until(10, phaseIs("w1", paused))

			assert.Empty(t, s.log, "nothing is pulled, cordoned or upgraded")
			assert.Equal(t, rolloutPaused, d.Status.Rollout.Phase)
			assert.Equal(t, tt.wantReason, cond(t, d, v1alpha1.ConditionStalled).Reason)
			for _, m := range tt.wantMessage {
				assert.Contains(t, nodeMessage(d, "w1"), m)
			}
		})
	}
}

func TestUpgradeRefusedOnAnotherNodePullsNothing(t *testing.T) {
	in := upgradeInput("w1", "w2")
	in.Desired.Nodes[1].Installer = "registry.example/installer:" + talosTo
	s := newSim(t, in)
	d := s.until(10, phaseIs("w1", paused))

	assert.Empty(t, s.log)
	assert.Equal(t, ReasonInstallerNotPinned, cond(t, d, v1alpha1.ConditionStalled).Reason)
	assert.Contains(t, nodeMessage(d, "w1"), "w2: the installer registry.example/installer:"+talosTo+" names no digest")

	// Fixing Git means a new revision; here the desired state changes in place
	// and the pause lifts on the next decision.
	s.in.Desired.Nodes[1].Installer = pinnedInstaller(talosTo)
	s.until(200, finished)
	assert.Equal(t, 1, strings.Count(strings.Join(s.log, "\n"), "PullInstaller w2"))
}

func TestKubernetesSupportWithoutUpgrade(t *testing.T) {
	tests := []struct {
		name         string
		talosUpgrade v1alpha1.TalosUpgradePolicy
		desiredTalos string
		nodeTalos    string
		kubelet      string
		wantPaused   bool
		wantMessage  []string
	}{
		{name: "supported", desiredTalos: talosTo, nodeTalos: talosTo, kubelet: "v1.37.1"},
		{
			name: "too new for the node's Talos", desiredTalos: talosTo, nodeTalos: talosTo, kubelet: "v1.38.0",
			wantPaused: true, wantMessage: []string{"kubelet v1.38.0", "1.14.7"},
		},
		{
			name: "too old for the node's Talos", nodeTalos: talosTo, kubelet: "v1.31.0",
			wantPaused: true, wantMessage: []string{"kubelet v1.31.0", "too old"},
		},
		{
			name: "same under talosUpgrade Controller", talosUpgrade: v1alpha1.TalosUpgradeController,
			desiredTalos: talosTo, nodeTalos: talosTo, kubelet: "v1.38.0",
			wantPaused: true, wantMessage: []string{"kubelet v1.38.0"},
		},
		{name: "Talos release unknown to the matrix holds nothing", desiredTalos: "v1.15.0", nodeTalos: "v1.15.0", kubelet: "v1.38.0"},
		{name: "Talos version unknown holds nothing", kubelet: "v1.38.0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dn, o := worker("w1"), live()
			dn.TalosVersion = tt.desiredTalos
			dn.Kubernetes = []ComponentVersion{{Component: ComponentKubelet, Version: tt.kubelet}}
			o.TalosVersion, o.KubeletVersion = tt.nodeTalos, tt.kubelet
			in := newInput([]DesiredNode{dn}, map[string]Observation{"w1": o})
			in.Policy.TalosUpgrade = tt.talosUpgrade
			d := startRollout(&in)

			n := node(t, d, "w1")
			if !tt.wantPaused {
				assert.Equal(t, acts(act(ActionDryRun, "w1")), d.Actions)
				return
			}
			require.Equal(t, paused, n.Phase)
			assert.Empty(t, d.Actions)
			assert.Equal(t, ReasonUnsupportedKubernetes, cond(t, d, v1alpha1.ConditionStalled).Reason)
			for _, m := range tt.wantMessage {
				assert.Contains(t, n.Message, m)
			}
		})
	}
}

func TestSkippedMinorWaitsUnderExternal(t *testing.T) {
	in := upgradeInput("w1")
	in.Policy.TalosUpgrade = v1alpha1.TalosUpgradeExternal
	in.Desired.Nodes[0].TalosVersion = "v1.16.0"
	d := startRollout(&in)
	n := node(t, d, "w1")
	assert.Equal(t, v1alpha1.NodePreflight, n.Phase)
	assert.Contains(t, n.Message, "waiting for the upgrade")
}
