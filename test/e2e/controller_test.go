//go:build e2e

package e2e

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/neticdk/go-stdlib/assert"
	"github.com/neticdk/go-stdlib/require"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
)

const (
	labelKey = "e2e.talos.netic.dk/marker"
	// liveChange is classified Live: Talos applies node labels without a
	// reboot. Talos 1.14 keeps them in KubeNodeConfig and rejects them in
	// machine.nodeLabels beside it.
	liveChange = `apiVersion: v1alpha1
kind: KubeNodeConfig
labels:
  e2e.talos.netic.dk/marker: live
`
	// rebootChange adds machine.env, which the classifier has no entry for, so
	// the change needs a reboot.
	rebootChange = liveChange + `---
machine:
  env:
    E2E_MARKER: reboot
`
)

// TestController runs the scenarios in order; each starts from the state the
// previous one left.
func TestController(t *testing.T) {
	steps := []struct {
		name   string
		reboot bool // needs a provisioner whose nodes can reboot
		fn     func(*testing.T)
	}{
		{"adopted configuration is in sync", false, testAdoptedInSync},
		{"DiffOnly reports a change and applies nothing", false, testDiffOnly},
		{"Reconcile applies a live change", true, testLiveChange},
		{"a reboot-requiring change waits for approval", false, testAwaitsApproval},
		{"an approved reboot reboots the worker and never the controller's node", true, testApprovedReboot},
	}
	for _, s := range steps {
		ok := t.Run(s.name, func(t *testing.T) {
			if s.reboot && !env.prov.canReboot() {
				t.Skipf("the %s provisioner cannot reboot nodes or report boot IDs", env.prov.name())
			}
			s.fn(t)
		})
		if !ok {
			t.Fatalf("stopping: %q failed and later steps build on it", s.name)
		}
	}
}

func testAdoptedInSync(t *testing.T) {
	before := snapshotVersions(t)
	set := waitForSet(t, 5*time.Minute, "every node InSync", func(s *v1alpha1.MachineConfigSet) bool {
		return allNodes(s, func(n v1alpha1.NodeStatus) bool { return n.Phase == v1alpha1.NodeInSync })
	})
	for _, n := range set.Status.Nodes {
		assert.Equal(t, n.ChangeCount, int32(0), "node %s changes", n.Name)
	}
	assert.Equal(t, snapshotVersions(t), before, "MachineConfig versions")
}

func testDiffOnly(t *testing.T) {
	before := snapshotVersions(t)
	_, err := env.publish(t.Context(), liveChange)
	require.NoError(t, err)

	set := waitForSet(t, 5*time.Minute, "every node OutOfSync", func(s *v1alpha1.MachineConfigSet) bool {
		return allNodes(s, func(n v1alpha1.NodeStatus) bool { return n.Phase == v1alpha1.NodeOutOfSync })
	})
	for _, n := range set.Status.Nodes {
		require.Equal(t, len(n.Changes), 1, "node %s changes: %v", n.Name, n.Changes)
		assert.True(t, strings.HasPrefix(n.Changes[0].Path, "KubeNodeConfig/labels"), "node %s change path %s", n.Name, n.Changes[0].Path)
		assert.Equal(t, n.Changes[0].Class, "Live", "node %s change class", n.Name)
		assert.False(t, n.RebootRequired, "node %s rebootRequired", n.Name)
	}
	assert.Equal(t, snapshotVersions(t), before, "MachineConfig versions")
	for _, n := range env.nodes {
		assert.Equal(t, nodeLabel(t, n.Name), "", "label on %s", n.Name)
	}
}

func testLiveChange(t *testing.T) {
	setMode(t, v1alpha1.ModeReconcile)
	waitForSet(t, 15*time.Minute, "every node applied the live change", func(s *v1alpha1.MachineConfigSet) bool {
		return allNodes(s, func(n v1alpha1.NodeStatus) bool {
			return (n.Phase == v1alpha1.NodeInSync || n.Phase == v1alpha1.NodeCompleted) && n.RebootCount == 0
		})
	})
	for _, n := range env.nodes {
		assert.Equal(t, nodeLabel(t, n.Name), "live", "label on %s", n.Name)
		assert.False(t, nodeUnschedulable(t, n.Name), "%s cordoned", n.Name)
	}
}

func testAwaitsApproval(t *testing.T) {
	before := snapshotVersions(t)
	_, err := env.publish(t.Context(), rebootChange)
	require.NoError(t, err)

	// A rollout pins its revision, so the set switches to Reconcile only once
	// it has seen the reboot-requiring one. Without reboots, the live revision
	// was never applied.
	worker := env.workers()[0]
	waitForSet(t, 5*time.Minute, "the worker reports the reboot", func(s *v1alpha1.MachineConfigSet) bool {
		n := nodeStatus(s, worker.Name)
		return n != nil && n.RebootRequired
	})
	setMode(t, v1alpha1.ModeReconcile)

	set := waitForSet(t, 5*time.Minute, "the worker awaits approval", func(s *v1alpha1.MachineConfigSet) bool {
		n := nodeStatus(s, worker.Name)
		return s.Status.Rollout != nil && s.Status.Rollout.Phase == v1alpha1.RolloutAwaitingApproval &&
			n != nil && n.Phase == v1alpha1.NodeAwaitingApproval
	})
	cond := apimeta.FindStatusCondition(set.Status.Conditions, v1alpha1.ConditionApprovalRequired)
	require.NotNil(t, cond, "ApprovalRequired condition")
	assert.Equal(t, cond.Status, "True")
	assert.Contains(t, cond.Message, set.Status.Rollout.Digest)
	assert.Contains(t, nodeStatus(set, worker.Name).RebootPaths, "machine.env")
	if cp := nodeStatus(set, env.controlPlane().Name); cp != nil {
		assert.NotEqual(t, cp.Phase, v1alpha1.NodeDraining, "control plane phase")
	}

	// Nothing is written, cordoned or rebooted without the approval.
	assert.Equal(t, snapshotVersions(t), before, "MachineConfig versions")
	for _, n := range env.nodes {
		assert.False(t, nodeUnschedulable(t, n.Name), "%s cordoned", n.Name)
	}
}

func testApprovedReboot(t *testing.T) {
	set := getSet(t)
	require.NotNil(t, set.Status.Rollout, "rollout status")
	digest := set.Status.Rollout.Digest
	worker, cp := env.workers()[0], env.controlPlane()
	// The kubelet's boot ID shows a reboot; RebootCount is reset when a node completes.
	workerBoot, cpBoot := bootID(t, worker.Name), bootID(t, cp.Name)

	patch := client.MergeFrom(set.DeepCopy())
	set.Spec.Rollout.ApprovedReboot = &v1alpha1.RebootApproval{Digest: digest}
	require.NoError(t, env.kube.Patch(t.Context(), set, patch))

	// The controller runs on the only control plane, so that node pauses on
	// the controller-node gate, which comes before the single control-plane one.
	set = waitForSet(t, 20*time.Minute, "the worker rebooted and the control plane paused", func(s *v1alpha1.MachineConfigSet) bool {
		w, c := nodeStatus(s, worker.Name), nodeStatus(s, cp.Name)
		return w != nil && c != nil &&
			(w.Phase == v1alpha1.NodeCompleted || w.Phase == v1alpha1.NodeInSync) &&
			c.Phase == v1alpha1.NodePaused
	})
	assert.NotEqual(t, bootID(t, worker.Name), workerBoot, "worker boot ID")
	assert.Equal(t, bootID(t, cp.Name), cpBoot, "control plane boot ID")
	assert.Contains(t, nodeStatus(set, cp.Name).Message, "never reboots the node it runs on")

	// After the reboot the node runs what was staged; it booted from STATE, so
	// it has no persisted resource to read.
	active, err := env.machineConfig(t.Context(), worker, "v1alpha1")
	require.NoError(t, err)
	assert.Contains(t, string(active), "E2E_MARKER")
	assert.False(t, nodeUnschedulable(t, worker.Name), "worker cordoned after the reboot")
}

func getSet(t *testing.T) *v1alpha1.MachineConfigSet {
	t.Helper()
	var set v1alpha1.MachineConfigSet
	require.NoError(t, env.kube.Get(t.Context(), types.NamespacedName{Namespace: controllerNamespace, Name: objectName}, &set))
	return &set
}

func setMode(t *testing.T, mode v1alpha1.ConfigMode) {
	t.Helper()
	set := getSet(t)
	if set.Spec.Mode == mode {
		return
	}
	patch := client.MergeFrom(set.DeepCopy())
	set.Spec.Mode = mode
	require.NoError(t, env.kube.Patch(t.Context(), set, patch))
}

// waitForSet polls the MachineConfigSet until done holds, and fails the test
// with the last status it saw when the timeout passes.
func waitForSet(t *testing.T, timeout time.Duration, what string, done func(*v1alpha1.MachineConfigSet) bool) *v1alpha1.MachineConfigSet {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last *v1alpha1.MachineConfigSet
	for {
		set := &v1alpha1.MachineConfigSet{}
		err := env.kube.Get(t.Context(), types.NamespacedName{Namespace: controllerNamespace, Name: objectName}, set)
		if err == nil {
			last = set
			if done(set) {
				return set
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s; last status:\n%s", timeout, what, describe(last))
		}
		select {
		case <-t.Context().Done():
			t.Fatalf("waiting for %s: %v", what, t.Context().Err())
		case <-time.After(5 * time.Second):
		}
	}
}

func describe(s *v1alpha1.MachineConfigSet) string {
	if s == nil {
		return "  (none read)"
	}
	var b strings.Builder
	if r := s.Status.Rollout; r != nil {
		fmt.Fprintf(&b, "  rollout %s, digest %s: %s\n", r.Phase, r.Digest, r.Message)
	}
	for _, c := range s.Status.Conditions {
		fmt.Fprintf(&b, "  condition %s=%s %s: %s\n", c.Type, c.Status, c.Reason, c.Message)
	}
	for _, n := range s.Status.Nodes {
		fmt.Fprintf(&b, "  node %s %s, changes %v, reboots %d: %s\n", n.Name, n.Phase, n.Changes, n.RebootCount, n.Message)
	}
	return b.String()
}

func allNodes(s *v1alpha1.MachineConfigSet, ok func(v1alpha1.NodeStatus) bool) bool {
	if len(s.Status.Nodes) != len(env.nodes) {
		return false
	}
	for _, n := range s.Status.Nodes {
		if !ok(n) {
			return false
		}
	}
	return true
}

func nodeStatus(s *v1alpha1.MachineConfigSet, name string) *v1alpha1.NodeStatus {
	for i := range s.Status.Nodes {
		if s.Status.Nodes[i].Name == name {
			return &s.Status.Nodes[i]
		}
	}
	return nil
}

func snapshotVersions(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, n := range env.nodes {
		v, err := env.configVersions(t.Context(), n)
		require.NoError(t, err)
		out[n.Name] = v
	}
	return out
}

func kubeNode(t *testing.T, name string) *corev1.Node {
	t.Helper()
	var n corev1.Node
	require.NoError(t, env.kube.Get(t.Context(), types.NamespacedName{Name: name}, &n))
	return &n
}

func nodeLabel(t *testing.T, name string) string {
	t.Helper()
	return kubeNode(t, name).Labels[labelKey]
}

func nodeUnschedulable(t *testing.T, name string) bool {
	t.Helper()
	return kubeNode(t, name).Spec.Unschedulable
}

func bootID(t *testing.T, name string) string {
	t.Helper()
	return kubeNode(t, name).Status.NodeInfo.BootID
}
