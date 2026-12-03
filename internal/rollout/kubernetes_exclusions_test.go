package rollout

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
)

func triedOn(tries []string, node string) []string {
	var out []string
	for _, t := range tries {
		if strings.HasPrefix(t, node+" ") {
			out = append(out, t)
		}
	}
	return out
}

func TestKubernetesUpgradeLeavesAHeldWorkerAlone(t *testing.T) {
	s := newKubeSim(t, threeControlPlanes())
	s.approveOn = true
	s.in.Held = map[string]string{"w2": "spec.rollout.heldNodes"}
	d := s.run(400)

	require.Equal(t, v1alpha1.RolloutCompleted, d.Status.Rollout.Phase, d.Status.Rollout.Message)
	assert.Empty(t, triedOn(s.tries, "w2"))
	assert.Equal(t, v1alpha1.NodeHeld, node(t, d, "w2").Phase)
	assert.Contains(t, s.tries, "w1 Kubelet")
}

func TestKubernetesUpgradeWaitsForAHeldControlPlane(t *testing.T) {
	s := newKubeSim(t, threeControlPlanes())
	s.approveOn = true
	s.in.Held = map[string]string{"cp3": "spec.rollout.heldNodes"}
	d := s.run(200)

	assert.Equal(t, []string{"cp1 APIServer", "cp2 APIServer"}, s.tries,
		"nothing moves past the API server step while a held control plane runs the old one")
	assert.Equal(t, v1alpha1.NodeHeld, node(t, d, "cp3").Phase)
	assert.Equal(t, stepControllers, d.Status.Rollout.KubernetesStep)
	assert.Contains(t, node(t, d, "cp1").Message, "waiting for every API server to run v1.36.0 or newer")
	assert.Contains(t, node(t, d, "cp1").Message, "cp3 v1.35.0")

	s.in.Held = nil
	d = s.run(400)
	require.Equal(t, v1alpha1.RolloutCompleted, d.Status.Rollout.Phase, d.Status.Rollout.Message)
	assert.Equal(t, "cp3 APIServer", s.tries[2], "the released control plane takes the API server step first")
}

func TestKubernetesUpgradeSkipsAControlPlaneInMaintenance(t *testing.T) {
	nodes := threeControlPlanes()
	nodes["cp3"].maintenance = true
	s := newKubeSim(t, nodes)
	s.approveOn = true
	d := s.run(400)

	require.Equal(t, v1alpha1.RolloutCompleted, d.Status.Rollout.Phase, d.Status.Rollout.Message)
	assert.Empty(t, triedOn(s.tries, "cp3"))
	assert.Equal(t, v1alpha1.NodeMaintenance, node(t, d, "cp3").Phase)
	assert.True(t, slices.Contains(s.tries, "w2 Kubelet"))
}

func TestKubernetesStepKeepsHeldAndMaintenanceNodesOut(t *testing.T) {
	nodes := threeControlPlanes()
	nodes["w2"].maintenance = true
	s := newKubeSim(t, nodes)
	s.approveOn = true
	s.in.Held = map[string]string{"w1": "spec.rollout.heldNodes"}
	events := map[string]int{}
	steps := map[v1alpha1.KubernetesStep]bool{}
	for range 400 {
		d := s.run(1)
		for _, e := range d.Events {
			events[e.Reason]++
		}
		r := d.Status.Rollout
		if r != nil && r.Phase == v1alpha1.RolloutCompleted {
			break
		}
		if r != nil {
			steps[r.KubernetesStep] = true
		}
		assert.Equal(t, v1alpha1.NodeHeld, node(t, d, "w1").Phase)
		assert.Equal(t, v1alpha1.NodeMaintenance, node(t, d, "w2").Phase)
	}
	assert.Len(t, steps, 4, "the rollout went through every step")
	assert.Equal(t, 1, events[ReasonNodeHeld], "a step start does not hold the node again")
	assert.Zero(t, events[ReasonNodeMaintenance], "a node never seen running raises no warning")
	assert.Empty(t, triedOn(s.tries, "w1"))
	assert.Empty(t, triedOn(s.tries, "w2"))
}

// TestKubernetesChecksReportOneReason covers the order of the checks of a
// Talos and a Kubernetes upgrade, so that a node pauses for the reason the
// operator has to fix first.
func TestKubernetesChecksReportOneReason(t *testing.T) {
	t.Run("a skipped minor is reported before the support matrix", func(t *testing.T) {
		dn, o := worker("w1"), live()
		dn.TalosVersion = talosTo
		dn.Kubernetes = []ComponentVersion{{Component: ComponentKubelet, Version: "v1.38.0"}}
		o.TalosVersion, o.KubeletVersion = talosTo, "v1.36.0"
		o.ActiveKubernetes = []ComponentVersion{{Component: ComponentKubelet, Version: "v1.36.0"}}
		in := newInput([]DesiredNode{dn}, map[string]Observation{"w1": o})
		in.Policy.KubernetesUpgrade = v1alpha1.KubernetesUpgradeController
		d := startRollout(&in)

		assert.Equal(t, paused, node(t, d, "w1").Phase)
		assert.Equal(t, ReasonKubernetesVersionSkip, cond(t, d, v1alpha1.ConditionStalled).Reason)
	})
	t.Run("both upgrades in one revision are reported before an unpinned installer", func(t *testing.T) {
		s := newKubeSim(t, threeControlPlanes())
		s.in.Policy.TalosUpgrade = v1alpha1.TalosUpgradeController
		for i := range s.in.Desired.Nodes {
			s.in.Desired.Nodes[i].TalosVersion = "v1.14.7"
			s.in.Desired.Nodes[i].Installer = "factory.talos.dev/installer/abc:v1.14.7"
		}
		s.observe()
		for name := range s.nodes {
			obs(&s.in, name, func(o *Observation) { o.TalosVersion = "v1.14.5" })
		}
		d := Decide(s.in)
		s.in.Status = d.Status
		d = Decide(s.in)
		assert.Equal(t, ReasonKubernetesWithTalos, cond(t, d, v1alpha1.ConditionStalled).Reason)
		assert.Empty(t, d.Actions)
	})
}
