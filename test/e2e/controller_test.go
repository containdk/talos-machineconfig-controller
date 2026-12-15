//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
	"github.com/containdk/talos-machineconfig-controller/pkg/machineconfig"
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
	if env.controlPlanes != 1 {
		t.Skipf("the scenarios expect the controller on the only control plane; E2E_CONTROL_PLANES is %d", env.controlPlanes)
	}
	steps := []struct {
		name   string
		reboot bool // needs a provisioner whose nodes can reboot
		fn     func(*testing.T)
	}{
		{"adopted configuration is in sync", false, testAdoptedInSync},
		// Every later step then resolves with the bundle recovered from the
		// control plane: a wrong one shows as certificate and key changes.
		{"without a stored bundle the secrets are recovered from the control plane", false, testRecoversWithoutBundle},
		{"DiffOnly reports a change and applies nothing", false, testDiffOnly},
		{"Reconcile applies a live change", true, testLiveChange},
		{"a reboot-requiring change waits for approval", false, testAwaitsApproval},
		{"an approval for another digest is ignored", false, testOtherDigestIgnored},
		{"an approved reboot drains and reboots the workers and never the controller's node", true, testApprovedReboot},
		{"the controller upgrades Talos on the workers and never on its own node", true, testTalosUpgrade},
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
		assert.Equal(t, int32(0), n.ChangeCount, "node %s changes", n.Name)
	}
	assert.Equal(t, before, snapshotVersions(t), "MachineConfig versions")
}

func testRecoversWithoutBundle(t *testing.T) {
	before := snapshotVersions(t)
	var s corev1.Secret
	key := types.NamespacedName{Namespace: controllerNamespace, Name: "talos-secrets-" + objectName}
	require.NoError(t, env.kube.Get(t.Context(), key, &s))
	delete(s.Data, machineconfig.SecretKeyTalosSecrets)
	require.NoError(t, env.kube.Update(t.Context(), &s))

	set := waitForSet(t, 5*time.Minute, "the source resolved and every node InSync", func(s *v1alpha1.MachineConfigSet) bool {
		c := apimeta.FindStatusCondition(s.Status.Conditions, v1alpha1.ConditionSourceReady)
		return c != nil && c.Status == metav1.ConditionTrue &&
			allNodes(s, func(n v1alpha1.NodeStatus) bool { return n.Phase == v1alpha1.NodeInSync })
	})
	for _, n := range set.Status.Nodes {
		assert.Equal(t, int32(0), n.ChangeCount, "node %s changes", n.Name)
	}
	assert.Equal(t, before, snapshotVersions(t), "MachineConfig versions")
}

func testDiffOnly(t *testing.T) {
	before := snapshotVersions(t)
	_, err := env.publish(t.Context(), liveChange)
	require.NoError(t, err)

	set := waitForSet(t, 5*time.Minute, "every node OutOfSync", func(s *v1alpha1.MachineConfigSet) bool {
		return allNodes(s, func(n v1alpha1.NodeStatus) bool { return n.Phase == v1alpha1.NodeOutOfSync })
	})
	for _, n := range set.Status.Nodes {
		require.Equal(t, 1, len(n.Changes), "node %s changes: %v", n.Name, n.Changes)
		assert.True(t, strings.HasPrefix(n.Changes[0].Path, "KubeNodeConfig/labels"), "node %s change path %s", n.Name, n.Changes[0].Path)
		assert.Equal(t, "Live", n.Changes[0].Class, "node %s change class", n.Name)
		assert.False(t, n.RebootRequired, "node %s rebootRequired", n.Name)
	}
	assert.Equal(t, before, snapshotVersions(t), "MachineConfig versions")
	for _, n := range env.nodes {
		assert.Equal(t, "", nodeLabel(t, n.Name), "label on %s", n.Name)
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
		assert.Equal(t, "live", nodeLabel(t, n.Name), "label on %s", n.Name)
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
	assert.Equal(t, metav1.ConditionTrue, cond.Status)
	assert.Contains(t, cond.Message, set.Status.Rollout.Digest)
	assert.Contains(t, nodeStatus(set, worker.Name).RebootPaths, "machine.env")
	if cp := nodeStatus(set, env.controlPlane().Name); cp != nil {
		assert.NotEqual(t, cp.Phase, v1alpha1.NodeDraining, "control plane phase")
	}

	// Nothing is written, cordoned or rebooted without the approval.
	assert.Equal(t, before, snapshotVersions(t), "MachineConfig versions")
	for _, n := range env.nodes {
		assert.False(t, nodeUnschedulable(t, n.Name), "%s cordoned", n.Name)
	}
}

func testOtherDigestIgnored(t *testing.T) {
	set := getSet(t)
	require.NotNil(t, set.Status.Rollout, "rollout status")
	before := snapshotVersions(t)

	otherDigest := "sha256:" + strings.Repeat("0", 64)
	approve(t, otherDigest)

	// Nothing reports that an approval did not match, so the step watches for
	// a while that the rollout does not move.
	worker := env.workers()[0]
	deadline := time.Now().Add(45 * time.Second)
	for time.Now().Before(deadline) {
		s := getSet(t)
		n := nodeStatus(s, worker.Name)
		require.NotNil(t, n)
		require.Equal(t, v1alpha1.RolloutAwaitingApproval, s.Status.Rollout.Phase, "rollout phase")
		require.Equal(t, v1alpha1.NodeAwaitingApproval, n.Phase, "worker phase")
		time.Sleep(5 * time.Second)
	}
	cond := apimeta.FindStatusCondition(getSet(t).Status.Conditions, v1alpha1.ConditionApprovalRequired)
	require.NotNil(t, cond, "ApprovalRequired condition")
	assert.Equal(t, metav1.ConditionTrue, cond.Status)
	assert.Equal(t, before, snapshotVersions(t), "MachineConfig versions")
	for _, n := range env.nodes {
		assert.False(t, nodeUnschedulable(t, n.Name), "%s cordoned", n.Name)
	}
}

func testApprovedReboot(t *testing.T) {
	set := getSet(t)
	require.NotNil(t, set.Status.Rollout, "rollout status")
	digest := set.Status.Rollout.Digest
	workers, cp := env.workers(), env.controlPlane()
	require.Len(t, workers, 2, "workers")
	held, plain := workers[0], workers[1]

	// The first worker runs a pod whose budget refuses every eviction, and an
	// operator cordoned it before the rollout. The controller must wait for
	// the budget and leave that cordon in place.
	pod := startBlockedWorkload(t, held.Name)
	setUnschedulable(t, held.Name, true)
	t.Cleanup(func() { setUnschedulable(t, held.Name, false) })

	// The kubelet's boot ID shows a reboot; RebootCount is reset when a node completes.
	boots := map[string]string{}
	for _, n := range env.nodes {
		boots[n.Name] = bootID(t, n.Name)
	}

	approve(t, digest)

	waitForSet(t, 10*time.Minute, "the drain of "+held.Name+" to wait for the budget", func(s *v1alpha1.MachineConfigSet) bool {
		n := nodeStatus(s, held.Name)
		return n != nil && n.Phase == v1alpha1.NodeDraining &&
			strings.Contains(n.Message, workloadNamespace+"/") && strings.Contains(n.Message, "disruption budget")
	})
	assert.Equal(t, boots[held.Name], bootID(t, held.Name), "%s rebooted while its drain was blocked", held.Name)
	assert.Contains(t, nodeStatus(getSet(t), held.Name).Message, pod)

	require.NoError(t, env.kube.Delete(t.Context(), &policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{Namespace: workloadNamespace, Name: workloadName},
	}))

	// The first worker reboots and keeps the operator's cordon. A cordoned
	// node counts as unavailable, so with a budget of one the second worker
	// waits until the operator brings the first back.
	waitForSet(t, 20*time.Minute, plain.Name+" to wait for the disruption budget", func(s *v1alpha1.MachineConfigSet) bool {
		h, p := nodeStatus(s, held.Name), nodeStatus(s, plain.Name)
		return h != nil && p != nil &&
			(h.Phase == v1alpha1.NodeCompleted || h.Phase == v1alpha1.NodeInSync) &&
			strings.Contains(p.Message, "disruption budget") && strings.Contains(p.Message, held.Name)
	})
	assert.True(t, nodeUnschedulable(t, held.Name), "%s lost the cordon an operator set", held.Name)
	assert.Equal(t, boots[plain.Name], bootID(t, plain.Name), "%s rebooted while the budget was used", plain.Name)
	setUnschedulable(t, held.Name, false)

	// The controller runs on the only control plane, so that node pauses on
	// the controller-node gate, which comes before the single control-plane one.
	set = waitForSet(t, 20*time.Minute, "both workers rebooted and the control plane paused", func(s *v1alpha1.MachineConfigSet) bool {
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
		assert.NotEqual(t, bootID(t, w.Name), boots[w.Name], "%s boot ID", w.Name)
		// After the reboot the node runs what was staged; it booted from
		// STATE, so it has no persisted resource to read.
		active, err := env.machineConfig(t.Context(), w, "v1alpha1")
		require.NoError(t, err)
		assert.Contains(t, string(active), "E2E_MARKER", "%s configuration", w.Name)
	}
	assert.Equal(t, boots[cp.Name], bootID(t, cp.Name), "control plane boot ID")
	assert.Contains(t, nodeStatus(set, cp.Name).Message, "never reboots the node it runs on")

	assert.False(t, nodeUnschedulable(t, plain.Name), "%s still cordoned after its reboot", plain.Name)
}

const (
	workloadNamespace = "e2e-workload"
	workloadName      = "blocked"
)

// startBlockedWorkload runs one pod of a Deployment on node, with a
// PodDisruptionBudget that refuses its eviction, and returns the pod name.
// A bare pod would be refused as unmanaged instead.
func startBlockedWorkload(t *testing.T, node string) string {
	t.Helper()
	ctx := t.Context()
	labels := map[string]string{"app": workloadName}
	one := int32(1)
	minAvailable := intstr.FromInt32(1)
	objects := []client.Object{
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: workloadNamespace}},
		&appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Namespace: workloadNamespace, Name: workloadName},
			Spec: appsv1.DeploymentSpec{
				Replicas: &one,
				Selector: &metav1.LabelSelector{MatchLabels: labels},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: labels},
					Spec: corev1.PodSpec{
						NodeSelector: map[string]string{corev1.LabelHostname: node},
						Containers:   []corev1.Container{{Name: "pause", Image: workloadImage}},
					},
				},
			},
		},
		&policyv1.PodDisruptionBudget{
			ObjectMeta: metav1.ObjectMeta{Namespace: workloadNamespace, Name: workloadName},
			Spec: policyv1.PodDisruptionBudgetSpec{
				MinAvailable: &minAvailable,
				Selector:     &metav1.LabelSelector{MatchLabels: labels},
			},
		},
	}
	for _, o := range objects {
		require.NoError(t, env.kube.Create(ctx, o), "create %T", o)
	}

	var name string
	deadline := time.Now().Add(5 * time.Minute)
	for name == "" {
		var pods corev1.PodList
		require.NoError(t, env.kube.List(ctx, &pods, client.InNamespace(workloadNamespace), client.MatchingLabels(labels)))
		for _, p := range pods.Items {
			if p.Spec.NodeName == node && p.Status.Phase == corev1.PodRunning {
				name = p.Name
			}
		}
		if name == "" {
			require.True(t, time.Now().Before(deadline), "the blocked workload did not start on %s", node)
			time.Sleep(5 * time.Second)
		}
	}
	return name
}

func approve(t *testing.T, digest string) {
	t.Helper()
	set := getSet(t)
	patch := client.MergeFrom(set.DeepCopy())
	set.Spec.Rollout.ApprovedReboot = &v1alpha1.RebootApproval{Digest: digest}
	require.NoError(t, env.kube.Patch(t.Context(), set, patch))
}

// setUnschedulable cordons or uncordons a node. It runs from t.Cleanup too,
// where t.Context() is already cancelled, so it uses its own context.
func setUnschedulable(t *testing.T, name string, unschedulable bool) {
	t.Helper()
	ctx := context.Background()
	var n corev1.Node
	require.NoError(t, env.kube.Get(ctx, types.NamespacedName{Name: name}, &n))
	patch := client.MergeFrom(n.DeepCopy())
	n.Spec.Unschedulable = unschedulable
	require.NoError(t, env.kube.Patch(ctx, &n, patch))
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
