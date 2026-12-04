//go:build e2e

package e2e

import (
	"fmt"
	"regexp"
	"slices"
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
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
	"github.com/containdk/talos-machineconfig-controller/internal/rollout"
	"github.com/containdk/talos-machineconfig-controller/pkg/machineconfig"
)

// kubernetesTarget is the Kubernetes release the cluster is upgraded to. It
// is one minor release after E2E_KUBERNETES_FROM, as the controller allows.
var kubernetesTarget = getenv("E2E_KUBERNETES_TO", "1.37.3")

// threeControlPlanes carries what the steps of TestThreeControlPlanes hand
// on to each other.
type threeControlPlanes struct {
	talos   talosClients
	monitor *rolloutMonitor
	// installer is the patch that moves the installer to upgradeTarget. The
	// Kubernetes revision keeps it, or the nodes would be downgraded.
	installer string
	worker    node
	// firstCP is the control plane the rollout reaches first.
	firstCP node
	before  clusterState
}

// TestThreeControlPlanes upgrades Talos and then Kubernetes on a cluster with
// three control planes, on which the controller runs two replicas and so
// manages the cluster it runs in. The Talos rollout meets, in order: an
// upgrade window that closes during the worker's drain, an API outage that
// kills both replicas during that drain, a handover of the leader's node,
// and an outage between a second handover and its takeover. Each step starts
// from the state the one before left.
func TestThreeControlPlanes(t *testing.T) {
	if !env.prov.canReboot() {
		t.Skipf("the %s provisioner cannot reboot nodes; run with E2E_PROVISIONER=qemu E2E_CONTROL_PLANES=3", env.prov.name())
	}
	if env.controlPlanes != 3 {
		t.Skipf("needs E2E_CONTROL_PLANES=3; this cluster has %d control plane", env.controlPlanes)
	}
	workers, cps := env.workers(), env.controlPlaneNodes()
	require.Len(t, workers, 1, "workers")
	require.Len(t, cps, 3, "control planes")
	s := &threeControlPlanes{talos: newTalosClients(t), worker: workers[0], firstCP: cps[0], monitor: startRolloutMonitor(t)}

	steps := []struct {
		name string
		fn   func(*testing.T)
	}{
		{"two replicas run on different control planes", s.replicasSpread},
		{"adopted configuration is in sync", testAdoptedInSync},
		{"a Talos upgrade waits for approval with every installer pulled", s.upgradeAwaitsApproval},
		{"a window that closes during a drain returns the node to service unchanged", s.windowClosesDuringDrain},
		{"a restart during an API outage holds the rollout until resumed", s.restartDuringOutage},
		{"the leader's control plane is upgraded after a handover", s.handover},
		{"an outage between handover and takeover holds the rollout until resumed", s.outageBeforeTakeover},
		{"every node runs the new Talos release, upgraded once and one at a time", s.upgradeCompletes},
		{"a Kubernetes minor upgrade waits for approval", s.kubernetesAwaitsApproval},
		{"the Kubernetes upgrade keeps every component within the version skew", s.kubernetesUpgrade},
	}
	for _, st := range steps {
		if !t.Run(st.name, st.fn) {
			t.Fatalf("stopping: %q failed and later steps build on it", st.name)
		}
	}
}

func (s *threeControlPlanes) replicasSpread(t *testing.T) {
	var d appsv1.Deployment
	require.NoError(t, env.kube.Get(t.Context(), types.NamespacedName{Namespace: controllerNamespace, Name: controllerName}, &d))
	require.NotNil(t, d.Spec.Replicas)
	assert.Equal(t, int32(2), *d.Spec.Replicas, "replicas")
	aff := d.Spec.Template.Spec.Affinity
	require.NotNil(t, aff, "affinity")
	require.NotNil(t, aff.PodAntiAffinity, "pod anti-affinity")
	required := aff.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution
	require.Len(t, required, 1, "required anti-affinity terms")
	assert.Equal(t, corev1.LabelHostname, required[0].TopologyKey)

	require.Eventually(t, func() bool { return len(replicaPods(t)) == 2 }, 5*time.Minute, 5*time.Second, "two ready replicas")
	nodes := map[string]bool{}
	for _, n := range replicaNodes(t) {
		assert.Equal(t, machineconfig.RoleControlPlane, n.Role, "role of %s, which runs a replica", n.Name)
		nodes[n.Name] = true
	}
	assert.Len(t, nodes, 2, "replicas share a node")
	require.Eventually(t, func() bool { return nodes[leaderNode(t)] }, 2*time.Minute, 2*time.Second, "one replica leads")
}

func (s *threeControlPlanes) upgradeAwaitsApproval(t *testing.T) {
	ctx := t.Context()
	for _, n := range env.nodes {
		require.NotContains(t, osImage(t, n.Name), upgradeTarget, "%s already runs %s", n.Name, upgradeTarget)
	}
	s.installer = installerPatch(t, upgradeTarget)

	set := getSet(t)
	patch := client.MergeFrom(set.DeepCopy())
	set.Spec.Mode = v1alpha1.ModeReconcile
	set.Spec.Rollout.TalosUpgrade = v1alpha1.TalosUpgradeController
	// Long enough for the worker's drain to outlast the window step and the
	// outage step, which both happen while a PodDisruptionBudget blocks it.
	set.Spec.Rollout.Drain.Timeout = metav1.Duration{Duration: 20 * time.Minute}
	require.NoError(t, env.kube.Patch(ctx, set, patch))

	startBlockedWorkload(t, s.worker.Name)
	startAPIBlockAgents(t)
	s.before = observeState(t)
	_, err := env.publish(ctx, s.installer)
	require.NoError(t, err)

	set = waitForSet(t, 20*time.Minute, "the upgrade to await approval with every installer pulled", func(s *v1alpha1.MachineConfigSet) bool {
		if s.Status.Rollout == nil || s.Status.Rollout.Phase != v1alpha1.RolloutAwaitingApproval {
			return false
		}
		return allNodes(s, func(n v1alpha1.NodeStatus) bool { return n.Upgrade != nil && n.Upgrade.Pulled })
	})
	for _, n := range set.Status.Nodes {
		assert.Equal(t, upgradeTarget, n.Upgrade.To, "%s upgrade target", n.Name)
	}
	after := observeState(t)
	assert.Equal(t, s.before.versions, after.versions, "MachineConfig versions")
	assert.Equal(t, s.before.boots, after.boots, "boot IDs")
	assert.Equal(t, s.before.unschedulable, after.unschedulable, "cordons")
}

// windowClosesDuringDrain approves the upgrade, lets the worker's drain stall
// on a PodDisruptionBudget, and then closes the window before the install
// could finish. The worker has to come back into service as it was, and no
// node may move until the next window opens.
func (s *threeControlPlanes) windowClosesDuringDrain(t *testing.T) {
	ctx := t.Context()
	approve(t, getSet(t).Status.Rollout.Digest)
	waitForSet(t, 10*time.Minute, s.worker.Name+" to drain against the budget", func(set *v1alpha1.MachineConfigSet) bool {
		n := nodeStatus(set, s.worker.Name)
		return n != nil && n.Phase == v1alpha1.NodeDraining && strings.Contains(n.Message, "disruption budget")
	})
	require.True(t, nodeUnschedulable(t, s.worker.Name), "%s cordoned for its drain", s.worker.Name)

	// The window is open, but closes well before the install, reboot and
	// recovery could finish; the next one opens a few minutes later.
	now := time.Now().UTC().Truncate(time.Second)
	next := now.Add(3 * time.Minute)
	set := getSet(t)
	patch := client.MergeFrom(set.DeepCopy())
	set.Spec.Rollout.Window = &v1alpha1.UpgradeWindow{Ranges: []v1alpha1.WindowRange{
		{Start: metav1.NewTime(now.Add(-time.Hour)), End: metav1.NewTime(now.Add(40 * time.Second))},
		{Start: metav1.NewTime(next), End: metav1.NewTime(next.Add(4 * time.Hour))},
	}}
	require.NoError(t, env.kube.Patch(ctx, set, patch))

	waitForSet(t, 3*time.Minute, s.worker.Name+" to stop draining", func(set *v1alpha1.MachineConfigSet) bool {
		n := nodeStatus(set, s.worker.Name)
		return n != nil && n.Phase == v1alpha1.NodePreflight
	})
	require.Eventually(t, func() bool { return !nodeUnschedulable(t, s.worker.Name) }, 2*time.Minute, 2*time.Second,
		"%s back in service", s.worker.Name)
	assert.True(t, eventRecorded(t, rollout.ReasonWindowClosed, s.worker.Name), "an %s event names %s", rollout.ReasonWindowClosed, s.worker.Name)

	// Unchanged: the blocked pod was never evicted, and no node was written or rebooted.
	assert.True(t, workloadRunsOn(t, s.worker.Name), "the blocked workload still runs on %s", s.worker.Name)
	after := observeState(t)
	assert.Equal(t, s.before.versions, after.versions, "MachineConfig versions")
	assert.Equal(t, s.before.boots, after.boots, "boot IDs")
	assert.NotContains(t, osImage(t, s.worker.Name), upgradeTarget, "%s OS image", s.worker.Name)

	for time.Now().Before(next.Add(-15 * time.Second)) {
		set := getSet(t)
		for _, n := range set.Status.Nodes {
			require.NotContains(t, disruptive, n.Phase, "%s is %s before the next window", n.Name, n.Phase)
		}
		for _, n := range env.nodes {
			require.False(t, nodeUnschedulable(t, n.Name), "%s cordoned before the next window", n.Name)
		}
		time.Sleep(5 * time.Second)
	}

	waitForSet(t, 5*time.Minute, s.worker.Name+" to drain again in the next window", func(set *v1alpha1.MachineConfigSet) bool {
		n := nodeStatus(set, s.worker.Name)
		return n != nil && n.Phase == v1alpha1.NodeDraining
	})
	assert.False(t, time.Now().Before(next), "%s drained before the next window opened at %s", s.worker.Name, next)

	set = getSet(t)
	patch = client.MergeFrom(set.DeepCopy())
	set.Spec.Rollout.Window = nil
	require.NoError(t, env.kube.Patch(ctx, set, patch))
}

// restartDuringOutage cuts the API while the worker drains, kills both
// replicas, and brings the API back. The new leader cannot tell what its
// predecessor did, so it holds the rollout, and nothing moves until a resume.
func (s *threeControlPlanes) restartDuringOutage(t *testing.T) {
	ctx := t.Context()
	require.Equal(t, v1alpha1.NodeDraining, nodeStatus(getSet(t), s.worker.Name).Phase, "%s phase", s.worker.Name)
	before := observeState(t)
	replicas := replicaNodes(t)

	cutAPI(t)
	// Past the renew deadline, ten seconds, the leader has lost the election
	// lease without being able to record anything.
	time.Sleep(20 * time.Second)
	killReplicas(t, s.talos, replicas)
	restoreAPI(t)

	hold := waitForHold(t, rollout.ReasonTakeoverUnverified)
	assert.Contains(t, hold.Message, s.worker.Name, "hold message")
	assertHeld(t, time.Minute, before)

	// While held, the leader can move without effect; the handover step needs
	// it on the control plane the rollout reaches first.
	placeLeader(t, s.talos, s.firstCP)
	require.NotNil(t, getSet(t).Status.Rollout.Hold, "the hold ended when the leader moved")

	require.NoError(t, env.kube.Delete(ctx, &policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{Namespace: workloadNamespace, Name: workloadName},
	}))
	resume(t)
	waitForSet(t, 5*time.Minute, "the rollout to go on", func(set *v1alpha1.MachineConfigSet) bool {
		n := nodeStatus(set, s.worker.Name)
		return set.Status.Rollout.Hold == nil && n != nil && n.Phase != v1alpha1.NodeDraining
	})
}

// handover waits for the first control plane, where the leader runs: the
// leader hands the rollout to the other replica, which upgrades the node once.
func (s *threeControlPlanes) handover(t *testing.T) {
	waitForSet(t, 40*time.Minute, s.firstCP.Name+" upgraded", func(set *v1alpha1.MachineConfigSet) bool {
		n := nodeStatus(set, s.firstCP.Name)
		return n != nil && (n.Phase == v1alpha1.NodeCompleted || n.Phase == v1alpha1.NodeInSync) && !n.CordonedByController
	})
	boots, handovers, etcdBefore, _, _, _ := s.monitor.snapshot()
	for _, n := range []node{s.worker, s.firstCP} {
		assert.Len(t, boots[n.Name], 2, "%s boots", n.Name)
		assert.Contains(t, osImage(t, n.Name), upgradeTarget, "%s OS image", n.Name)
	}
	assert.Equal(t, 3, etcdBefore[s.firstCP.Name], "healthy etcd members before %s was disrupted", s.firstCP.Name)
	i := slices.IndexFunc(handovers, func(h v1alpha1.Handover) bool { return h.Node == s.firstCP.Name })
	require.GreaterOrEqual(t, i, 0, "no handover recorded for %s: %v", s.firstCP.Name, handovers)
	h := handovers[i]
	assert.NotEmpty(t, h.AcceptedBy, "handover accepted")
	assert.Contains(t, h.Successors, h.AcceptedBy, "the handover was accepted by a recorded successor")
	assert.NotEqual(t, h.Leader, h.AcceptedBy, "leader and successor")
	assert.NotEqual(t, s.firstCP.Name, leaderNode(t), "the leader runs on the node it handed over")
}

// outageBeforeTakeover waits for the leader to hand over its node while the
// election is blocked, so no replica takes over. It then cuts the API, kills
// both replicas, brings the API back and lets a leader be elected. That
// leader was not running when the handover was recorded, so it holds.
func (s *threeControlPlanes) outageBeforeTakeover(t *testing.T) {
	// The next control plane starts a cooldown, one minute, after the first
	// completed, so the election is blocked before the leader can hand over.
	blockElection(t)
	lead := leaderNode(t)
	require.NotEmpty(t, lead, "a replica leads")
	require.NotContains(t, osImage(t, lead), upgradeTarget, "the leader's node %s is upgraded already", lead)

	set := waitForSet(t, 40*time.Minute, "a handover of "+lead, func(set *v1alpha1.MachineConfigSet) bool {
		r := set.Status.Rollout
		return r != nil && r.Handover != nil && r.Handover.Node == lead
	})
	require.Empty(t, set.Status.Rollout.Handover.AcceptedBy, "the handover was accepted although the election is blocked")
	// The successor would take over within a retry period; give it several.
	time.Sleep(10 * time.Second)
	set = getSet(t)
	require.NotNil(t, set.Status.Rollout.Handover)
	require.Empty(t, set.Status.Rollout.Handover.AcceptedBy, "the handover was accepted although the election is blocked")
	assert.Empty(t, leaderHolder(t), "a replica leads although the election is blocked")
	before := observeState(t)
	replicas := replicaNodes(t)

	cutAPI(t)
	time.Sleep(20 * time.Second)
	killReplicas(t, s.talos, replicas)
	restoreAPI(t)
	allowElection(t)

	hold := waitForHold(t, rollout.ReasonHandoverUnverified)
	assert.Contains(t, hold.Message, lead, "hold message")
	assertHeld(t, time.Minute, before)
	resume(t)
	waitForSet(t, 5*time.Minute, "the rollout to go on", func(set *v1alpha1.MachineConfigSet) bool {
		return set.Status.Rollout.Hold == nil
	})
}

func (s *threeControlPlanes) upgradeCompletes(t *testing.T) {
	ctx := t.Context()
	waitForSet(t, 60*time.Minute, "the Talos upgrade to complete", func(set *v1alpha1.MachineConfigSet) bool {
		return set.Status.Rollout != nil && set.Status.Rollout.Phase == v1alpha1.RolloutCompleted
	})
	s.monitor.stop()
	boots, handovers, etcdBefore, etcdLeast, most, note := s.monitor.snapshot()

	for _, n := range env.nodes {
		assert.Contains(t, osImage(t, n.Name), upgradeTarget, "%s OS image", n.Name)
		v, err := env.talosctl(ctx, "-n", n.IP, "version", "--short")
		require.NoError(t, err)
		_, server, _ := strings.Cut(v, "Server:")
		assert.Contains(t, server, upgradeTarget, "%s talosctl version", n.Name)
		assert.Len(t, boots[n.Name], 2, "%s boots: %v", n.Name, boots[n.Name])
		assert.False(t, nodeUnschedulable(t, n.Name), "%s still cordoned", n.Name)
	}
	assert.Equal(t, 1, most, "nodes out of service at once: %s", note)
	for _, n := range env.controlPlaneNodes() {
		assert.Equal(t, 3, etcdBefore[n.Name], "healthy etcd members when %s was first seen disrupted", n.Name)
		assert.NoError(t, s.talos.etcdHealthy(ctx, n), "etcd on %s", n.Name)
	}
	assert.GreaterOrEqual(t, etcdLeast, 2, "fewest healthy etcd members while a control plane was disrupted")
	accepted := slices.ContainsFunc(handovers, func(h v1alpha1.Handover) bool { return h.AcceptedBy != "" })
	assert.True(t, accepted, "no handover was accepted: %v", handovers)
}

var kubernetesComponent = regexp.MustCompile(`((?:^|/)(?:kubelet|kube-apiserver|kube-controller-manager|kube-scheduler)):v\d+\.\d+\.\d+`)

func (s *threeControlPlanes) kubernetesAwaitsApproval(t *testing.T) {
	ctx := t.Context()
	from := "v" + env.kubernetesFrom
	for _, n := range env.nodes {
		assert.Equal(t, from, kubeNode(t, n.Name).Status.NodeInfo.KubeletVersion, "%s kubelet", n.Name)
	}

	set := getSet(t)
	patch := client.MergeFrom(set.DeepCopy())
	set.Spec.Rollout.KubernetesUpgrade = v1alpha1.KubernetesUpgradeController
	set.Spec.Rollout.ApprovedReboot = nil
	// Ten node steps follow, each a live change; the default minute between
	// them adds nothing to what the test checks.
	set.Spec.Rollout.Cooldown = metav1.Duration{Duration: 15 * time.Second}
	require.NoError(t, env.kube.Patch(ctx, set, patch))

	s.before = observeState(t)
	// The images keep their repositories; only the version moves, as a site
	// does in Git. kube-proxy stays, since the controller does not upgrade it.
	_, err := env.publishEach(ctx, func(n node, cfg []byte) ([]byte, error) {
		out, err := applyPatch(cfg, s.installer)
		if err != nil {
			return nil, err
		}
		moved := 0
		out = kubernetesComponent.ReplaceAllFunc(out, func(m []byte) []byte {
			moved++
			return kubernetesComponent.ReplaceAll(m, []byte("${1}:v"+kubernetesTarget))
		})
		if want := map[machineconfig.Role]int{machineconfig.RoleControlPlane: 4, machineconfig.RoleWorker: 1}[n.Role]; moved < want {
			return nil, fmt.Errorf("moved %d Kubernetes images, expected %d", moved, want)
		}
		return out, nil
	})
	require.NoError(t, err)

	set = waitForSet(t, 10*time.Minute, "the Kubernetes upgrade to await approval", func(s *v1alpha1.MachineConfigSet) bool {
		r := s.Status.Rollout
		return r != nil && r.Phase == v1alpha1.RolloutAwaitingApproval && r.KubernetesStep == v1alpha1.KubernetesStepAPIServer
	})
	cond := apimeta.FindStatusCondition(set.Status.Conditions, v1alpha1.ConditionApprovalRequired)
	require.NotNil(t, cond, "ApprovalRequired condition")
	assert.Equal(t, metav1.ConditionTrue, cond.Status)
	assert.Contains(t, cond.Message, set.Status.Rollout.Digest)
	assert.Equal(t, s.before.versions, observeState(t).versions, "MachineConfig versions before the approval")
	v, ok := readVersions(t)
	require.True(t, ok, "reading the component versions")
	for node, got := range v.apiServers {
		assert.Equal(t, from, got, "API server on %s", node)
	}
	approve(t, set.Status.Rollout.Digest)
}

// kubernetesUpgrade follows the upgrade and checks the skew every few
// seconds, so every step and every node within it is checked.
func (s *threeControlPlanes) kubernetesUpgrade(t *testing.T) {
	to := "v" + kubernetesTarget
	var steps []v1alpha1.KubernetesStep
	checks := 0
	deadline := time.Now().Add(60 * time.Minute)
	for {
		v, ok := readVersions(t)
		if ok {
			checks++
			require.Empty(t, v.skewProblems(), "version skew: %s", v)
		}
		set := getSet(t)
		r := set.Status.Rollout
		if r != nil && r.KubernetesStep != "" && (len(steps) == 0 || steps[len(steps)-1] != r.KubernetesStep) {
			steps = append(steps, r.KubernetesStep)
			t.Logf("Kubernetes step %s: %s", r.KubernetesStep, v)
		}
		if r != nil && r.Phase == v1alpha1.RolloutCompleted && ok && allAt(v.kubelets, to) && allAt(v.apiServers, to) && len(v.apiServers) == 3 {
			break
		}
		require.True(t, time.Now().Before(deadline), "the Kubernetes upgrade did not complete; last status:\n%s", describe(set))
		require.False(t, r != nil && r.Phase == v1alpha1.RolloutPaused, "the rollout paused:\n%s", describe(set))
		time.Sleep(5 * time.Second)
	}
	t.Logf("checked the skew %d times over steps %v", checks, steps)

	want := []v1alpha1.KubernetesStep{v1alpha1.KubernetesStepAPIServer, v1alpha1.KubernetesStepControllerManagerScheduler, v1alpha1.KubernetesStepKubelet}
	var seen []v1alpha1.KubernetesStep
	for _, st := range steps {
		if slices.Contains(want, st) {
			seen = append(seen, st)
		}
	}
	assert.Equal(t, want, seen, "Kubernetes steps in order")

	v, ok := readVersions(t)
	require.True(t, ok)
	for name, versions := range map[string]map[string]string{"controller manager": v.controllerManagers, "scheduler": v.schedulers} {
		assert.Len(t, versions, 3, "%ss", name)
		assert.True(t, allAt(versions, to), "%ss: %v", name, versions)
	}
	after := observeState(t)
	assert.Equal(t, s.before.boots, after.boots, "a Kubernetes upgrade rebooted a node")
	for _, n := range env.nodes {
		assert.False(t, after.unschedulable[n.Name], "%s cordoned", n.Name)
	}
}

func allAt(versions map[string]string, want string) bool {
	if len(versions) == 0 {
		return false
	}
	for _, v := range versions {
		if v != want {
			return false
		}
	}
	return true
}

// eventRecorded reports whether an event with the reason was raised on the
// MachineConfigSet with a message that names the node.
func eventRecorded(t *testing.T, reason, nodeName string) bool {
	t.Helper()
	var events corev1.EventList
	require.NoError(t, env.kube.List(t.Context(), &events, client.InNamespace(controllerNamespace)))
	for _, e := range events.Items {
		if e.Reason == reason && e.InvolvedObject.Name == objectName && strings.Contains(e.Message, nodeName) {
			return true
		}
	}
	return false
}

// workloadRunsOn reports whether the blocked workload's pod runs on the node.
func workloadRunsOn(t *testing.T, nodeName string) bool {
	t.Helper()
	var pods corev1.PodList
	require.NoError(t, env.kube.List(t.Context(), &pods, client.InNamespace(workloadNamespace), client.MatchingLabels{"app": workloadName}))
	for _, p := range pods.Items {
		if p.Spec.NodeName == nodeName && p.Status.Phase == corev1.PodRunning && p.DeletionTimestamp == nil {
			return true
		}
	}
	return false
}
