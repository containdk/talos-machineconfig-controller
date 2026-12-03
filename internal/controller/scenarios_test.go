package controller

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
	"github.com/containdk/talos-machineconfig-controller/internal/kubernetes"
	"github.com/containdk/talos-machineconfig-controller/internal/rollout"
	"github.com/containdk/talos-machineconfig-controller/internal/source"
	"github.com/containdk/talos-machineconfig-controller/internal/talos"
	"github.com/containdk/talos-machineconfig-controller/pkg/machineconfig"
)

// These tests cover the scenarios of section 14 of the plan that need the
// reconciler, the real rollout.Decide and fake Talos and Kubernetes clients
// together. Each one names its scenario number.

const extraAddr = "10.0.0.3"

// realDecide switches the fixture to the real state machine in Reconcile mode.
func (f *fixture) realDecide() {
	f.t.Helper()
	f.r.Decide = rollout.Decide
	f.setMode(v1alpha1.ModeReconcile)
}

// needsRebootOn gives a node a configuration that needs a reboot, approves the
// resulting digest, and lets every drain finish at once.
func (f *fixture) needsRebootOn(i int) {
	f.t.Helper()
	f.nodes[i].Tokenized = append(bytes.Clone(f.nodes[i].Tokenized), []byte("-reboot")...)
	f.fetcher.set("rev1", f.nodes)
	digest := f.desiredDigest()
	f.updateSet(func(s *v1alpha1.MachineConfigSet) {
		s.Spec.Rollout.ApprovedReboot = &v1alpha1.RebootApproval{Digest: digest}
	})
	f.kube.mu.Lock()
	f.kube.drain = kubernetes.DrainResult{Done: true}
	f.kube.mu.Unlock()
}

// addNode adds a node to the source; synced puts it in sync on Talos at addr.
func (f *fixture) addNode(name string, role machineconfig.Role, addr string, synced bool) {
	f.t.Helper()
	cfg := "cfg-" + name
	f.nodes = append(f.nodes, machineconfig.NodeConfig{
		Node:      machineconfig.Node{Name: name, Role: role, Address: addr},
		Tokenized: []byte(cfg),
	})
	f.fetcher.set("rev1", f.nodes)
	if synced {
		f.talos.mu.Lock()
		f.talos.nodes[addr] = syncedNode("resolved:"+cfg, "boot-"+name)
		f.talos.mu.Unlock()
	}
}

// restart replaces the reconciler with a new one over the same clients, as a
// controller restart does: everything it held in memory is gone.
func (f *fixture) restart() {
	old := f.r
	if old.Runner != nil {
		old.Runner.Stop()
	}
	f.r = &MachineConfigSetReconciler{
		Client:              old.Client,
		APIReader:           old.APIReader,
		Recorder:            old.Recorder,
		Fetcher:             old.Fetcher,
		Snapshots:           old.Snapshots,
		Talos:               old.Talos,
		Kubernetes:          old.Kubernetes,
		Readers:             old.Readers,
		LoadDir:             old.LoadDir,
		Resolve:             old.Resolve,
		Digest:              old.Digest,
		Version:             old.Version,
		InstallerImage:      old.InstallerImage,
		KubernetesVersions:  old.KubernetesVersions,
		Compare:             old.Compare,
		Decide:              old.Decide,
		ControllerNamespace: old.ControllerNamespace,
		ControllerNodeName:  old.ControllerNodeName,
		LeaseDuration:       old.LeaseDuration,
		Now:                 old.Now,
		Clock:               old.Clock,
		busyRetry:           old.busyRetry,
		Metrics:             old.Metrics,
	}
}

// reachable takes a node's Talos API down or brings it back.
func (f *fakeTalos) reachable(addr string, up bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nodes[addr].unreachable = !up
}

func (k *fakeKube) setUnavailable(names ...string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.unavailable = names
}

func (k *fakeKube) setNode(name string, st kubernetes.NodeState) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.nodes[name] = st
}

func (k *fakeKube) isCordoned(name string) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.cordoned[name]
}

func nodePhase(phase v1alpha1.NodePhase, name string) func(*v1alpha1.MachineConfigSet) bool {
	return func(set *v1alpha1.MachineConfigSet) bool {
		n := nodeStatus(set, name)
		return n != nil && n.Phase == phase
	}
}

// writes returns the calls that change a node: everything but a dry run.
func writes(calls []string) []string {
	var out []string
	for _, c := range calls {
		if !strings.HasPrefix(c, opDryRun) {
			out = append(out, c)
		}
	}
	return out
}

func rolloutPhase(t *testing.T, set *v1alpha1.MachineConfigSet) v1alpha1.RolloutPhase {
	t.Helper()
	require.NotNil(t, set.Status.Rollout)
	return set.Status.Rollout.Phase
}

// Scenario 7: a node that does not come back after its reboot fails, the
// rollout pauses, and the node is neither rebooted again nor uncordoned.
func TestScenarioNodeDoesNotReturnAfterReboot(t *testing.T) {
	f := newFixture(t)
	f.needsRebootOn(1)
	f.realDecide()
	f.talos.onReboot = func(n *fakeTalosNode) {
		n.unreachable = true
		f.kube.setNode("w1", kubernetes.NodeState{Exists: true, Unschedulable: true})
	}

	set := f.runUntil(80, time.Minute, nodePhase(v1alpha1.NodeFailed, "w1"))
	require.Equal(t, v1alpha1.NodeFailed, nodeStatus(set, "w1").Phase)
	assert.Equal(t, v1alpha1.RolloutPaused, rolloutPhase(t, set))
	assert.Contains(t, nodeStatus(set, "w1").Message, "did not come back")
	assert.True(t, hasEvent(f.events(), "Warning "+rollout.ReasonNodeFailed))

	calls := f.talos.callLog()
	assert.Equal(t, 1, count(calls, "Apply 10.0.0.2 Staged"))
	assert.Equal(t, 1, count(calls, "Reboot 10.0.0.2"))
	assert.NotContains(t, f.kube.callLog(), "Uncordon w1")
	assert.True(t, f.kube.isCordoned("w1"), "a failed node stays cordoned")

	kcalls := f.kube.callLog()
	for range 5 {
		f.advance(10 * time.Minute)
		f.mustReconcile()
	}
	assert.Equal(t, calls, f.talos.callLog(), "nothing is written to Talos after the failure")
	assert.Equal(t, kcalls, f.kube.callLog())
	assert.Equal(t, v1alpha1.NodeFailed, nodeStatus(f.get(setName), "w1").Phase)
}

// Scenario 8: a restart while a drain is blocked loses the drain result held
// in memory, and the new process cannot tell the restart from an outage, so
// it holds the rollout. After a resume it drains again and neither cordons
// nor stages twice.
func TestScenarioRestartDuringDrain(t *testing.T) {
	f := newFixture(t)
	f.needsRebootOn(1)
	f.kube.drain = kubernetes.DrainResult{Remaining: 1, BlockedBy: []string{"default/app"}}
	f.realDecide()

	set := f.runUntil(10, 5*time.Second, nodePhase(v1alpha1.NodeDraining, "w1"))
	require.Equal(t, v1alpha1.NodeDraining, nodeStatus(set, "w1").Phase)
	f.advance(5 * time.Second)
	f.mustReconcile()
	drains := count(f.kube.callLog(), "DrainStep w1")

	f.restart()
	for range 3 {
		f.advance(5 * time.Second)
		f.mustReconcile()
	}
	set = f.get(setName)
	w := nodeStatus(set, "w1")
	assert.Equal(t, v1alpha1.NodeDraining, w.Phase)
	assert.True(t, w.CordonedByController, "the cordon is known from status, not memory")
	require.NotNil(t, set.Status.Rollout.Hold)
	assert.Equal(t, rollout.ReasonTakeoverUnverified, set.Status.Rollout.Hold.Reason)
	assert.Equal(t, drains, count(f.kube.callLog(), "DrainStep w1"), "nothing is evicted while held")
	assert.Empty(t, writes(f.talos.callLog()), "nothing is staged while the drain is blocked")

	f.kube.mu.Lock()
	f.kube.drain = kubernetes.DrainResult{Done: true}
	f.kube.mu.Unlock()
	f.restart()
	f.updateSet(func(s *v1alpha1.MachineConfigSet) { s.Annotations = map[string]string{v1alpha1.AnnotationResume: "1"} })
	set = f.runUntil(60, 20*time.Second, completed)
	assert.Equal(t, v1alpha1.RolloutCompleted, rolloutPhase(t, set))

	calls := f.talos.callLog()
	assert.Equal(t, 1, count(calls, "DryRun 10.0.0.2"))
	assert.Equal(t, 1, count(calls, "Apply 10.0.0.2 Staged"))
	assert.Equal(t, 1, count(calls, "Reboot 10.0.0.2"))
	kcalls := f.kube.callLog()
	assert.Equal(t, 1, count(kcalls, "Cordon w1"))
	assert.Equal(t, 1, count(kcalls, "Uncordon w1"))
	assert.False(t, f.kube.isCordoned("w1"))
}

// Scenario 8: a restart while the node reboots does not reboot it again. The
// new process holds the rollout, also once the node is back, and after a
// resume verifies the node.
func TestScenarioRestartDuringReboot(t *testing.T) {
	f := newFixture(t)
	f.needsRebootOn(1)
	f.realDecide()
	f.talos.onReboot = func(n *fakeTalosNode) { n.unreachable = true }

	set := f.runUntil(20, 5*time.Second, nodePhase(v1alpha1.NodeRebooting, "w1"))
	require.Equal(t, v1alpha1.NodeRebooting, nodeStatus(set, "w1").Phase)
	require.Equal(t, 1, count(f.talos.callLog(), "Reboot 10.0.0.2"))

	f.restart()
	for range 3 {
		f.advance(time.Minute)
		f.mustReconcile()
	}
	set = f.get(setName)
	assert.Equal(t, v1alpha1.NodeRebooting, nodeStatus(set, "w1").Phase)
	assert.True(t, stalledWith(rollout.ReasonTakeoverUnverified)(set))

	f.talos.reachable(workerAddr, true)
	f.advance(time.Minute)
	f.mustReconcile()
	assert.Equal(t, v1alpha1.NodeRebooting, nodeStatus(f.get(setName), "w1").Phase, "held while the node is back")

	f.updateSet(func(s *v1alpha1.MachineConfigSet) { s.Annotations = map[string]string{v1alpha1.AnnotationResume: "1"} })
	set = f.runUntil(60, 20*time.Second, completed)
	assert.Equal(t, v1alpha1.RolloutCompleted, rolloutPhase(t, set))
	assert.Equal(t, 1, count(f.talos.callLog(), "Reboot 10.0.0.2"))
	assert.Equal(t, "boot-w1-rebooted", f.talos.node(workerAddr).bootID)
	assert.Equal(t, "resolved:cfg-w1-reboot", string(f.talos.node(workerAddr).active))
	assert.False(t, f.kube.isCordoned("w1"))
}

// Scenario 12: a controller that restarts before every reconcile still takes a
// live change through dry run, try and commit exactly once each.
func TestScenarioRestartBeforeEveryReconcile(t *testing.T) {
	f := newFixture(t)
	f.talos.nodes[workerAddr].set([]byte("old"))
	f.realDecide()

	var set *v1alpha1.MachineConfigSet
	for range 40 {
		f.restart()
		f.mustReconcile()
		set = f.get(setName)
		if completed(set) {
			break
		}
		f.advance(10 * time.Second)
	}
	assert.Equal(t, v1alpha1.RolloutCompleted, rolloutPhase(t, set))

	calls := f.talos.callLog()
	assert.Equal(t, []string{"DryRun 10.0.0.2", "ApplyTry 10.0.0.2", "Apply 10.0.0.2 NoReboot"}, calls)
	assert.Equal(t, 1, f.snaps.saves)
	assert.Equal(t, "resolved:cfg-w1", string(f.talos.node(workerAddr).persisted))
}

// Scenario 9: the only control plane of the cluster the controller runs in is
// never rebooted, even with an approved digest, and also when the controller
// itself runs elsewhere.
func TestScenarioSingleControlPlaneOfOwnClusterPauses(t *testing.T) {
	f := newFixture(t)
	f.r.ControllerNodeName = "w1"
	f.needsRebootOn(0)
	f.realDecide()

	set := f.runUntil(20, 20*time.Second, nodePhase(v1alpha1.NodePaused, "cp1"))
	require.Equal(t, v1alpha1.NodePaused, nodeStatus(set, "cp1").Phase)
	assert.Equal(t, v1alpha1.RolloutPaused, rolloutPhase(t, set))
	c := condition(set, v1alpha1.ConditionStalled)
	require.NotNil(t, c)
	assert.Equal(t, metav1.ConditionTrue, c.Status)

	for range 5 {
		f.advance(time.Hour)
		f.mustReconcile()
	}
	assert.Empty(t, writes(f.talos.callLog()), "nothing is staged or rebooted")
	assert.Empty(t, f.kube.callLog(), "the control plane is not cordoned or drained")
}

// Scenario 9: a control plane among three waits while another etcd member is
// unhealthy, and is drained, staged and rebooted once the margin is back.
func TestScenarioControlPlaneRebootWaitsForEtcdQuorumMargin(t *testing.T) {
	f := newFixture(t)
	f.r.ControllerNodeName = "w1"
	f.addNode("cp2", machineconfig.RoleControlPlane, extraAddr, true)
	f.addNode("cp3", machineconfig.RoleControlPlane, "10.0.0.4", true)
	f.talos.nodes[cpAddr].etcdHealthy = true
	f.talos.nodes[extraAddr].etcdHealthy = false
	f.talos.nodes["10.0.0.4"].etcdHealthy = true
	f.talos.members = []talos.EtcdMember{{ID: 1, Hostname: "cp1"}, {ID: 2, Hostname: "cp2"}, {ID: 3, Hostname: "cp3"}}
	f.needsRebootOn(0)
	f.realDecide()

	for range 10 {
		f.mustReconcile()
		f.advance(20 * time.Second)
	}
	set := f.get(setName)
	cp := nodeStatus(set, "cp1")
	assert.Equal(t, v1alpha1.NodePreflight, cp.Phase)
	assert.Contains(t, cp.Message, "etcd quorum")
	assert.Empty(t, writes(f.talos.callLog()))
	assert.Empty(t, f.kube.callLog())

	f.talos.mu.Lock()
	f.talos.nodes[extraAddr].etcdHealthy = true
	f.talos.mu.Unlock()
	set = f.runUntil(60, 20*time.Second, completed)
	assert.Equal(t, v1alpha1.RolloutCompleted, rolloutPhase(t, set))
	calls := f.talos.callLog()
	assert.Equal(t, 1, count(calls, "Reboot 10.0.0.1"))
	assert.Equal(t, 1, count(calls, "EtcdForfeitLeadership 10.0.0.1"))
	assert.Less(t, lastIndex(calls, "EtcdForfeitLeadership 10.0.0.1"), lastIndex(calls, "Reboot 10.0.0.1"))
	for _, addr := range []string{extraAddr, "10.0.0.4", workerAddr} {
		for _, c := range calls {
			assert.NotContains(t, c, addr, "only cp1 is written to")
		}
	}
}

// Scenario 10: a configuration with a token the cluster Secret cannot resolve
// stalls before anything reaches a node, and names the node, never a value.
func TestScenarioTokenIncompleteConfiguration(t *testing.T) {
	f := newFixture(t)
	f.talos.nodes[workerAddr].set([]byte("old"))
	f.r.Resolve = func(tokenized []byte, s machineconfig.Secrets) ([]byte, error) {
		if bytes.Equal(tokenized, []byte("cfg-w1")) {
			return nil, fmt.Errorf("${talos-secret:cluster.token}: %w", machineconfig.ErrUnresolvedToken)
		}
		return fakeResolve(tokenized, s)
	}
	f.realDecide()

	for range 3 {
		f.mustReconcile()
		f.advance(time.Minute)
	}
	set := f.get(setName)
	c := condition(set, v1alpha1.ConditionStalled)
	require.NotNil(t, c)
	assert.Equal(t, metav1.ConditionTrue, c.Status)
	assert.Equal(t, ReasonInvalidConfiguration, c.Reason)
	assert.Contains(t, c.Message, "w1")
	assert.NotContains(t, c.Message, "resolved:")
	assert.Nil(t, set.Status.Rollout, "no rollout starts")
	assert.Empty(t, f.talos.callLog(), "not even a dry run")
	assert.Equal(t, 0, f.snaps.saves)
}

// Scenario 10: an artifact that does not load stalls with the revision named,
// and nothing reaches a node.
func TestScenarioInvalidConfiguration(t *testing.T) {
	f := newFixture(t)
	f.talos.nodes[workerAddr].set([]byte("old"))
	f.r.LoadDir = func(fs.FS, string) ([]machineconfig.NodeConfig, error) {
		return nil, errors.New("node w1: machine.yaml: yaml: line 3: mapping values are not allowed here")
	}
	f.realDecide()

	f.mustReconcile()
	set := f.get(setName)
	c := condition(set, v1alpha1.ConditionStalled)
	require.NotNil(t, c)
	assert.Equal(t, ReasonInvalidConfiguration, c.Reason)
	assert.Contains(t, c.Message, "rev1")
	src := condition(set, v1alpha1.ConditionSourceReady)
	require.NotNil(t, src)
	assert.Equal(t, metav1.ConditionFalse, src.Status)
	assert.Empty(t, f.talos.callLog())
}

// Scenario 10: a revision that turns out invalid while a rollout runs does not
// stop that rollout, which finishes from its snapshot; the new revision then stalls.
func TestScenarioInvalidRevisionDuringRollout(t *testing.T) {
	f := newFixture(t)
	f.talos.nodes[workerAddr].set([]byte("old"))
	f.realDecide()

	set := f.runUntil(10, 5*time.Second, nodePhase(v1alpha1.NodeApplying, "w1"))
	require.Equal(t, v1alpha1.NodeApplying, nodeStatus(set, "w1").Phase)

	next := testNodes()
	next[1].Tokenized = []byte("cfg-w1-unresolvable")
	f.fetcher.set("rev2", next)
	f.r.Resolve = func(tokenized []byte, s machineconfig.Secrets) ([]byte, error) {
		if bytes.HasSuffix(tokenized, []byte("unresolvable")) {
			return nil, machineconfig.ErrUnresolvedToken
		}
		return fakeResolve(tokenized, s)
	}

	set = f.runUntil(40, 10*time.Second, completed)
	assert.Equal(t, v1alpha1.RolloutCompleted, rolloutPhase(t, set))
	assert.Equal(t, "rev1", set.Status.Rollout.Revision)
	assert.Equal(t, "resolved:cfg-w1", string(f.talos.node(workerAddr).persisted))

	f.advance(time.Minute)
	f.mustReconcile()
	c := condition(f.get(setName), v1alpha1.ConditionStalled)
	require.NotNil(t, c)
	assert.Equal(t, ReasonInvalidConfiguration, c.Reason)
	assert.Contains(t, c.Message, "rev2")
	assert.Equal(t, 1, count(f.talos.callLog(), "Apply 10.0.0.2 NoReboot"))
}

// Scenario 11: a Talos client that cannot be built is a retried error, and
// nothing is decided or written.
func TestScenarioTalosClientUnavailable(t *testing.T) {
	f := newFixture(t)
	f.talos.newErr = errors.New("talosconfig: no endpoints")
	f.realDecide()

	_, err := f.reconcile()
	require.Error(t, err)
	set := f.get(setName)
	c := condition(set, v1alpha1.ConditionReady)
	require.NotNil(t, c)
	assert.Equal(t, metav1.ConditionFalse, c.Status)
	assert.Equal(t, ReasonTalosClientFailed, c.Reason)
	assert.Nil(t, set.Status.Rollout)
	assert.Empty(t, f.talos.callLog())
}

// Scenario 11: a node whose Talos API stops answering during verification is
// neither committed nor tried again while it is away, and the rollout finishes
// once it answers.
func TestScenarioTalosAPIUnavailableDuringRollout(t *testing.T) {
	f := newFixture(t)
	f.talos.nodes[workerAddr].set([]byte("old"))
	f.realDecide()

	set := f.runUntil(10, 5*time.Second, nodePhase(v1alpha1.NodeApplying, "w1"))
	require.Equal(t, v1alpha1.NodeApplying, nodeStatus(set, "w1").Phase)
	f.mustReconcile()
	require.Equal(t, 1, count(f.talos.callLog(), "ApplyTry 10.0.0.2"))

	f.talos.reachable(workerAddr, false)
	for range 4 {
		f.advance(30 * time.Second)
		f.mustReconcile()
	}
	set = f.get(setName)
	assert.Equal(t, v1alpha1.RolloutProgressing, rolloutPhase(t, set))
	assert.Equal(t, []string{"DryRun 10.0.0.2", "ApplyTry 10.0.0.2"}, f.talos.callLog())

	f.talos.reachable(workerAddr, true)
	set = f.runUntil(20, 20*time.Second, completed)
	assert.Equal(t, v1alpha1.RolloutCompleted, rolloutPhase(t, set))
	assert.Equal(t, []string{"DryRun 10.0.0.2", "ApplyTry 10.0.0.2", "Apply 10.0.0.2 NoReboot"}, f.talos.callLog())
}

// Scenario 11: without the target's Kubernetes API every node counts as
// unavailable, so an approved reboot waits for the budget and nothing is
// cordoned, drained, staged or rebooted until the API is back.
func TestScenarioKubernetesAPIUnavailable(t *testing.T) {
	f := newFixture(t)
	f.r.ControllerNodeName = "elsewhere"
	f.needsRebootOn(1)
	f.kube.newErr = errors.New("connection refused")
	f.realDecide()

	for range 10 {
		f.mustReconcile()
		f.advance(20 * time.Second)
	}
	set := f.get(setName)
	assert.Equal(t, v1alpha1.NodePreflight, nodeStatus(set, "w1").Phase)
	assert.Empty(t, writes(f.talos.callLog()))
	assert.Empty(t, f.kube.callLog())

	f.kube.newErr = nil
	set = f.runUntil(60, 20*time.Second, completed)
	assert.Equal(t, v1alpha1.RolloutCompleted, rolloutPhase(t, set))
	assert.Equal(t, 1, count(f.talos.callLog(), "Reboot 10.0.0.2"))
}

// Scenario 13: a new revision during a rollout waits; the pinned rollout
// finishes with what it started, and the new revision rolls out after it.
func TestScenarioNewRevisionDuringRollout(t *testing.T) {
	f := newFixture(t)
	f.talos.nodes[workerAddr].set([]byte("old"))
	f.realDecide()
	pinned := f.desiredDigest()

	set := f.runUntil(10, 5*time.Second, nodePhase(v1alpha1.NodeApplying, "w1"))
	require.Equal(t, v1alpha1.NodeApplying, nodeStatus(set, "w1").Phase)

	next := testNodes()
	next[1].Tokenized = []byte("cfg-w1-v2")
	f.fetcher.set("rev2", next)
	f.mustReconcile()
	set = f.get(setName)
	assert.Equal(t, pinned, set.Status.Rollout.Digest)
	assert.Equal(t, "rev1", set.Status.Rollout.Revision)

	set = f.runUntil(20, 10*time.Second, completed)
	assert.Equal(t, v1alpha1.RolloutCompleted, rolloutPhase(t, set))
	assert.Equal(t, "rev1", set.Status.Rollout.Revision)
	assert.Equal(t, pinned, set.Status.LastAppliedDigest)
	assert.Equal(t, "resolved:cfg-w1", string(f.talos.node(workerAddr).persisted))

	f.advance(time.Minute)
	set = f.runUntil(30, 10*time.Second, func(s *v1alpha1.MachineConfigSet) bool {
		return completed(s) && s.Status.Rollout.Revision == "rev2"
	})
	assert.Equal(t, "rev2", set.Status.Rollout.Revision)
	assert.Equal(t, "resolved:cfg-w1-v2", string(f.talos.node(workerAddr).persisted))
	calls := f.talos.callLog()
	assert.Equal(t, 2, count(calls, "ApplyTry 10.0.0.2"))
	assert.Equal(t, 2, count(calls, "Apply 10.0.0.2 NoReboot"))
	assert.Equal(t, 2, f.snaps.saves)
}

// talosByConfig serves each cluster's fake Talos by its talosconfig.
type talosByConfig map[string]*fakeTalos

func (m talosByConfig) New(ctx context.Context, cfg []byte, contextName string) (talos.Client, error) {
	f, ok := m[string(cfg)]
	if !ok {
		return nil, errors.New("unknown talosconfig")
	}
	return f.New(ctx, cfg, contextName)
}

// kubeByConfig serves each cluster's fake Kubernetes by its kubeconfig; nil is
// the cluster the controller runs in.
type kubeByConfig map[string]*fakeKube

func (m kubeByConfig) New(ctx context.Context, cfg []byte) (kubernetes.Cluster, error) {
	k, ok := m[string(cfg)]
	if !ok {
		return nil, errors.New("unknown kubeconfig")
	}
	return k.New(ctx, cfg)
}

// fetcherBySource serves each set's artifact by its source name.
type fetcherBySource map[string]*fakeFetcher

func (m fetcherBySource) Fetch(ctx context.Context, ref v1alpha1.SourceReference, namespace, path string) (*source.Artifact, error) {
	return m[ref.Name].Fetch(ctx, ref, namespace, path)
}

// Scenario 14: a managed cluster whose Talos and Kubernetes APIs do not answer
// holds back its own set only; the set of another cluster rolls out meanwhile.
func TestScenarioUnreachableClusterDoesNotBlockAnother(t *testing.T) {
	f := newFixture(t)
	f.talos.nodes[workerAddr].set([]byte("old"))

	far := newFakeTalos()
	for _, n := range testNodes() {
		far.nodes[n.Node.Address] = &fakeTalosNode{active: []byte("old"), persisted: []byte("old"), bootID: "far", unreachable: true}
	}
	farKube := newFakeKube()
	farKube.newErr = errors.New("dial tcp: i/o timeout")
	farFetcher := &fakeFetcher{}
	farFetcher.set("far-rev1", testNodes())

	f.r.Talos = talosByConfig{"talosconfig": f.talos, "talosconfig-far": far}
	f.r.Kubernetes = kubeByConfig{"": f.kube, "kubeconfig-far": farKube}
	f.r.Fetcher = fetcherBySource{"repo": f.fetcher, "far": farFetcher}

	f.create(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "talosconfig-far", Namespace: f.ns},
		Data:       map[string][]byte{"talosconfig": []byte("talosconfig-far")},
	})
	f.create(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "kubeconfig-far", Namespace: f.ns},
		Data:       map[string][]byte{"kubeconfig": []byte("kubeconfig-far")},
	})
	f.create(&v1alpha1.TalosCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "far", Namespace: f.ns},
		Spec: v1alpha1.TalosClusterSpec{
			TalosconfigSecretRef: v1alpha1.SecretKeyReference{Name: "talosconfig-far"},
			KubeconfigSecretRef:  &v1alpha1.SecretKeyReference{Name: "kubeconfig-far"},
			SecretsSecretRef:     v1alpha1.LocalObjectReference{Name: "secrets-c1"},
		},
	})
	f.createSet("far-set", func(s *v1alpha1.MachineConfigSet) {
		s.Spec.ClusterRef.Name = "far"
		s.Spec.SourceRef.Name = "far"
		s.Spec.Mode = v1alpha1.ModeReconcile
	})
	f.realDecide()

	var set *v1alpha1.MachineConfigSet
	for range 30 {
		_, err := f.reconcileSet("far-set")
		require.NoError(t, err)
		f.mustReconcile()
		set = f.get(setName)
		if completed(set) {
			break
		}
		f.advance(10 * time.Second)
	}
	assert.Equal(t, v1alpha1.RolloutCompleted, rolloutPhase(t, set))
	assert.Equal(t, "resolved:cfg-w1", string(f.talos.node(workerAddr).persisted))

	farSet := f.get("far-set")
	assert.Nil(t, farSet.Status.Rollout, "an unreachable cluster starts no rollout")
	for _, n := range farSet.Status.Nodes {
		assert.NotEqual(t, v1alpha1.NodeInSync, n.Phase, n.Name)
	}
	assert.Empty(t, far.callLog(), "nothing is written to the unreachable cluster")
	assert.Empty(t, farKube.callLog())
}

// Scenario 16: a node that is already unavailable uses up a budget of one, so
// an approved reboot waits, naming that node, until it recovers.
func TestScenarioUnhealthyNodesExhaustTheBudget(t *testing.T) {
	f := newFixture(t)
	f.r.ControllerNodeName = "elsewhere"
	f.addNode("w2", machineconfig.RoleWorker, extraAddr, true)
	f.kube.setUnavailable("w2")
	f.needsRebootOn(1)
	f.realDecide()

	for range 10 {
		f.mustReconcile()
		f.advance(20 * time.Second)
	}
	set := f.get(setName)
	w := nodeStatus(set, "w1")
	assert.Equal(t, v1alpha1.NodePreflight, w.Phase)
	assert.Contains(t, w.Message, "w2")
	assert.Empty(t, writes(f.talos.callLog()))
	assert.Empty(t, f.kube.callLog())

	f.kube.setUnavailable()
	set = f.runUntil(60, 20*time.Second, completed)
	assert.Equal(t, v1alpha1.RolloutCompleted, rolloutPhase(t, set))
	assert.Equal(t, 1, count(f.talos.callLog(), "Reboot 10.0.0.2"))
	assert.NotContains(t, strings.Join(f.talos.callLog(), "\n"), extraAddr)
}

// rotatingResolve resolves to content that depends on the cluster Secret, as
// a real resolution of a talos-secret token does.
func rotatingResolve(tokenized []byte, s machineconfig.Secrets) ([]byte, error) {
	out, err := fakeResolve(tokenized, s)
	if err != nil {
		return nil, err
	}
	return append(out, append([]byte(":"), s.TalosSecrets...)...), nil
}

func (f *fixture) rotateSecrets(value string) {
	f.t.Helper()
	var s corev1.Secret
	require.NoError(f.t, k8sClient.Get(f.ctx, client.ObjectKey{Namespace: f.ns, Name: "secrets-c1"}, &s))
	s.Data[machineconfig.SecretKeyTalosSecrets] = []byte(value)
	require.NoError(f.t, k8sClient.Update(f.ctx, &s))
}

// Scenario 17: a Secret rotated while the set is idle changes every resolved
// configuration and so the digest; the new digest rolls out like any change.
func TestScenarioSecretRotationWhileIdle(t *testing.T) {
	f := newFixture(t)
	f.r.Resolve = rotatingResolve
	f.talos.nodes[cpAddr].set([]byte("resolved:cfg-cp1:talos"))
	f.talos.nodes[workerAddr].set([]byte("resolved:cfg-w1:talos"))
	f.realDecide()

	f.mustReconcile()
	set := f.get(setName)
	assert.Nil(t, set.Status.Rollout, "in sync before the rotation")
	assert.Empty(t, f.talos.callLog(), "an unchanged configuration is not written")

	f.rotateSecrets("talos-rotated")
	set = f.runUntil(60, 20*time.Second, completed)
	assert.Equal(t, v1alpha1.RolloutCompleted, rolloutPhase(t, set))
	assert.Equal(t, "resolved:cfg-cp1:talos-rotated", string(f.talos.node(cpAddr).persisted))
	assert.Equal(t, "resolved:cfg-w1:talos-rotated", string(f.talos.node(workerAddr).persisted))
	assert.Equal(t, set.Status.Rollout.Digest, set.Status.LastAppliedDigest)
}

// Scenario 17: a Secret rotated during a rollout changes the digest away from
// the pinned one, so the rollout pauses and nothing more is written.
func TestScenarioSecretRotationDuringRollout(t *testing.T) {
	f := newFixture(t)
	f.r.Resolve = rotatingResolve
	f.talos.nodes[cpAddr].set([]byte("resolved:cfg-cp1:talos"))
	f.talos.nodes[workerAddr].set([]byte("old"))
	f.realDecide()

	set := f.runUntil(10, 5*time.Second, nodePhase(v1alpha1.NodeApplying, "w1"))
	require.Equal(t, v1alpha1.NodeApplying, nodeStatus(set, "w1").Phase)
	f.mustReconcile()
	calls := f.talos.callLog()
	require.Equal(t, 1, count(calls, "ApplyTry 10.0.0.2"))

	f.rotateSecrets("talos-rotated")
	for range 5 {
		f.advance(20 * time.Second)
		f.mustReconcile()
	}
	set = f.get(setName)
	assert.Equal(t, v1alpha1.RolloutPaused, rolloutPhase(t, set))
	c := condition(set, v1alpha1.ConditionStalled)
	require.NotNil(t, c)
	assert.Equal(t, rollout.ReasonDigestMismatch, c.Reason)
	assert.Equal(t, calls, f.talos.callLog(), "the try is not committed and nothing else is written")
}

// Scenario 18: a node in the source whose Talos API has never answered waits
// as not installed, does not hold up the rollout of the others, and joins a
// rollout of its own once it answers with an older configuration.
func TestScenarioNodeAddedBeforeInstall(t *testing.T) {
	f := newFixture(t)
	f.talos.nodes[workerAddr].set([]byte("old"))
	f.addNode("w2", machineconfig.RoleWorker, extraAddr, false)
	f.realDecide()

	set := f.runUntil(30, 10*time.Second, completed)
	assert.Equal(t, v1alpha1.RolloutCompleted, rolloutPhase(t, set))
	assert.Equal(t, v1alpha1.NodeAwaitingNode, nodeStatus(set, "w2").Phase)
	ready := condition(set, v1alpha1.ConditionReady)
	require.NotNil(t, ready)
	assert.Equal(t, metav1.ConditionTrue, ready.Status)

	f.talos.mu.Lock()
	f.talos.nodes[extraAddr] = syncedNode("installed", "boot-w2")
	f.talos.mu.Unlock()
	f.advance(time.Minute)
	set = f.runUntil(30, 10*time.Second, func(s *v1alpha1.MachineConfigSet) bool {
		return completed(s) && nodeStatus(s, "w2").Phase == v1alpha1.NodeInSync
	})
	assert.Equal(t, v1alpha1.NodeInSync, nodeStatus(set, "w2").Phase)
	assert.Equal(t, "resolved:cfg-w2", string(f.talos.node(extraAddr).persisted))
}

// Scenario 18: a node removed from the source is dropped from status with an
// event, and nothing is written to it.
func TestScenarioNodeRemoved(t *testing.T) {
	f := newFixture(t)
	f.addNode("w2", machineconfig.RoleWorker, extraAddr, true)
	f.realDecide()
	f.mustReconcile()
	require.NotNil(t, nodeStatus(f.get(setName), "w2"))

	f.nodes = f.nodes[:2]
	f.fetcher.set("rev2", f.nodes)
	f.advance(time.Minute)
	f.mustReconcile()
	set := f.get(setName)
	assert.Nil(t, nodeStatus(set, "w2"))
	assert.Nil(t, set.Status.Rollout, "removing a node starts no rollout")
	assert.True(t, hasEvent(f.events(), "Normal "+rollout.ReasonNodeRemoved))
	assert.Empty(t, f.talos.callLog())
}

// Scenario 18: a node whose address changes in the source is reached at its
// old address until the change is applied, then at the new one.
func TestScenarioNodeAddressChanged(t *testing.T) {
	f := newFixture(t)
	f.realDecide()
	f.mustReconcile()
	require.Equal(t, workerAddr, nodeStatus(f.get(setName), "w1").Address)

	f.nodes[1].Node.Address = extraAddr
	f.nodes[1].Tokenized = []byte("cfg-w1-moved")
	f.fetcher.set("rev2", f.nodes)
	set := f.runUntil(30, 10*time.Second, completed)
	assert.Equal(t, v1alpha1.RolloutCompleted, rolloutPhase(t, set))
	calls := f.talos.callLog()
	assert.Equal(t, []string{"DryRun 10.0.0.2", "ApplyTry 10.0.0.2", "Apply 10.0.0.2 NoReboot"}, calls,
		"every call goes to the address that answers")

	f.talos.mu.Lock()
	f.talos.nodes[extraAddr] = f.talos.nodes[workerAddr]
	delete(f.talos.nodes, workerAddr)
	f.talos.mu.Unlock()
	f.advance(time.Minute)
	f.mustReconcile()
	set = f.get(setName)
	w := nodeStatus(set, "w1")
	assert.Equal(t, extraAddr, w.Address)
	assert.Equal(t, v1alpha1.NodeInSync, w.Phase)
	assert.Equal(t, calls, f.talos.callLog(), "the move itself writes nothing")
}
