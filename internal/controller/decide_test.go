package controller

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/neticdk/go-stdlib/assert"
	"github.com/neticdk/go-stdlib/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
	"github.com/containdk/talos-machineconfig-controller/internal/kubernetes"
	"github.com/containdk/talos-machineconfig-controller/internal/rollout"
	"github.com/containdk/talos-machineconfig-controller/internal/talos"
)

// These tests run the real rollout.Decide against the fakes.

// runUntil reconciles, advancing the clock by step after each round, until
// done reports true or rounds run out. It returns the last status seen.
func (f *fixture) runUntil(rounds int, step time.Duration, done func(*v1alpha1.MachineConfigSet) bool) *v1alpha1.MachineConfigSet {
	f.t.Helper()
	var set *v1alpha1.MachineConfigSet
	for range rounds {
		f.mustReconcile()
		set = f.get(setName)
		if done(set) {
			return set
		}
		f.advance(step)
	}
	return set
}

func completed(set *v1alpha1.MachineConfigSet) bool {
	return set.Status.Rollout != nil && set.Status.Rollout.Phase == v1alpha1.RolloutCompleted
}

func stalledWith(reason string) func(*v1alpha1.MachineConfigSet) bool {
	return func(set *v1alpha1.MachineConfigSet) bool {
		c := condition(set, v1alpha1.ConditionStalled)
		return c != nil && c.Status == metav1.ConditionTrue && c.Reason == reason
	}
}

func count(calls []string, call string) int {
	n := 0
	for _, c := range calls {
		if c == call {
			n++
		}
	}
	return n
}

func lastIndex(calls []string, call string) int {
	for i := len(calls) - 1; i >= 0; i-- {
		if calls[i] == call {
			return i
		}
	}
	return -1
}

func TestRealDecideLiveChange(t *testing.T) {
	f := newFixture(t)
	f.r.Decide = rollout.Decide
	f.talos.nodes[workerAddr].set([]byte("old"))
	f.setMode(v1alpha1.ModeReconcile)

	set := f.runUntil(20, time.Minute, completed)
	require.NotNil(t, set.Status.Rollout)
	assert.Equal(t, set.Status.Rollout.Phase, v1alpha1.RolloutCompleted)
	assert.Equal(t, set.Status.LastAppliedDigest, f.desiredDigest())
	w := f.talos.node(workerAddr)
	assert.Equal(t, string(w.active), "resolved:cfg-w1")
	assert.Equal(t, string(w.persisted), "resolved:cfg-w1")
	assert.Equal(t, w.bootID, "boot-w1", "a live change never reboots")

	// The live path is dry run, try, verify, commit: one of each, in that order.
	calls := f.talos.callLog()
	assert.Equal(t, count(calls, "DryRun 10.0.0.2"), 1)
	assert.Equal(t, count(calls, "ApplyTry 10.0.0.2"), 1)
	assert.Equal(t, count(calls, "Apply 10.0.0.2 NoReboot"), 1)
	assert.Equal(t, count(calls, "Apply 10.0.0.2 Staged"), 0)
	assert.Less(t, slices.Index(calls, "DryRun 10.0.0.2"), slices.Index(calls, "ApplyTry 10.0.0.2"))
	assert.Less(t, slices.Index(calls, "ApplyTry 10.0.0.2"), slices.Index(calls, "Apply 10.0.0.2 NoReboot"))
	for _, c := range calls {
		assert.False(t, strings.HasPrefix(c, "Reboot"), "no reboot on a live change")
		assert.False(t, strings.Contains(c, cpAddr), "the node in sync is not written to")
	}
	assert.Equal(t, f.snaps.saves, 1)
	assert.Len(t, f.snaps.deletes, 1)

	ws := nodeStatus(set, "w1")
	require.NotNil(t, ws)
	assert.Equal(t, ws.Phase, v1alpha1.NodeInSync)
	assert.True(t, ws.PersistedInSync)
	assert.Nil(t, ws.Changes)
}

func TestRealDecideRebootWaitsForApproval(t *testing.T) {
	f := newFixture(t)
	f.r.Decide = rollout.Decide
	f.nodes[1].Tokenized = []byte("cfg-w1-reboot")
	f.fetcher.set("rev1", f.nodes)
	f.setMode(v1alpha1.ModeReconcile)

	for range 5 {
		f.mustReconcile()
		f.advance(time.Minute)
	}
	set := f.get(setName)
	c := condition(set, v1alpha1.ConditionApprovalRequired)
	require.NotNil(t, c)
	assert.Equal(t, c.Status, metav1.ConditionTrue)
	assert.Contains(t, c.Message, f.desiredDigest())
	require.NotNil(t, set.Status.Rollout)
	assert.Equal(t, set.Status.Rollout.Phase, v1alpha1.RolloutAwaitingApproval)
	assert.Equal(t, nodeStatus(set, "w1").Phase, v1alpha1.NodeAwaitingApproval)

	// The dry run validates the configuration first; nothing else is touched.
	assert.Equal(t, f.talos.callLog(), []string{"DryRun 10.0.0.2"})
	assert.Empty(t, f.kube.callLog(), "nothing is cordoned or drained without approval")
	w := f.talos.node(workerAddr)
	assert.Equal(t, string(w.active), "resolved:cfg-w1")
	assert.Equal(t, string(w.persisted), "resolved:cfg-w1")
}

func TestRealDecideDryRunRejectedPauses(t *testing.T) {
	f := newFixture(t)
	f.r.Decide = rollout.Decide
	f.talos.nodes[workerAddr].set([]byte("old"))
	f.talos.failOp(opDryRun, fmt.Errorf("%w: node 10.0.0.2: apply configuration: InvalidArgument: machine.network: field invalid", talos.ErrRejected))
	f.setMode(v1alpha1.ModeReconcile)

	set := f.runUntil(8, 20*time.Second, stalledWith(rollout.ReasonDryRunRejected))
	c := condition(set, v1alpha1.ConditionStalled)
	require.NotNil(t, c)
	assert.Equal(t, c.Status, metav1.ConditionTrue)
	assert.Equal(t, c.Reason, rollout.ReasonDryRunRejected)
	assert.Contains(t, c.Message, "w1")
	require.NotNil(t, set.Status.Rollout)
	assert.Equal(t, set.Status.Rollout.Phase, v1alpha1.RolloutPaused)

	ws := nodeStatus(set, "w1")
	require.NotNil(t, ws)
	assert.Equal(t, ws.Phase, v1alpha1.NodePaused)
	require.NotNil(t, ws.LastAction)
	assert.Equal(t, ws.LastAction.Type, string(rollout.ActionDryRun))
	assert.False(t, ws.LastAction.Acknowledged)
	assert.Contains(t, ws.LastAction.Error, "configuration rejected by the node")

	// Rejected once, and never tried: the node keeps running what it had.
	calls := f.talos.callLog()
	assert.Equal(t, calls, []string{"DryRun 10.0.0.2"})
	w := f.talos.node(workerAddr)
	assert.Equal(t, string(w.active), "old")
	assert.Equal(t, string(w.persisted), "old")

	// A few more rounds change nothing.
	for range 3 {
		f.advance(time.Minute)
		f.mustReconcile()
	}
	assert.Equal(t, f.talos.callLog(), calls)
}

func TestRealDecideDiffOnlyThenReconcile(t *testing.T) {
	f := newFixture(t)
	f.r.Decide = rollout.Decide
	f.talos.nodes[workerAddr].set([]byte("old"))
	// spec.mode is left at its default, DiffOnly.

	for range 3 {
		f.mustReconcile()
		f.advance(time.Minute)
	}
	set := f.get(setName)
	assert.Nil(t, set.Status.Rollout, "DiffOnly starts no rollout")
	ws := nodeStatus(set, "w1")
	require.NotNil(t, ws)
	assert.Equal(t, ws.Phase, v1alpha1.NodeOutOfSync)
	assert.Equal(t, ws.Changes, []v1alpha1.ConfigChange{{Path: "machine.network", Class: "Live"}})
	assert.Equal(t, ws.ChangeCount, int32(1))
	assert.False(t, ws.PersistedInSync)
	assert.False(t, ws.RebootRequired)
	assert.Contains(t, ws.Message, "DiffOnly")
	cp := nodeStatus(set, "cp1")
	require.NotNil(t, cp)
	assert.Equal(t, cp.Phase, v1alpha1.NodeInSync)
	assert.Nil(t, cp.Changes)
	c := condition(set, v1alpha1.ConditionReady)
	require.NotNil(t, c)
	assert.Equal(t, c.Status, metav1.ConditionFalse)
	assert.Equal(t, c.Reason, rollout.ReasonDiffOnly)
	assert.Empty(t, f.talos.callLog(), "DiffOnly issues no Talos write")
	assert.Empty(t, f.kube.callLog())

	// Switching to Reconcile starts the rollout, and it goes through the live path.
	f.setMode(v1alpha1.ModeReconcile)
	f.mustReconcile()
	set = f.get(setName)
	require.NotNil(t, set.Status.Rollout)
	assert.Equal(t, set.Status.Rollout.Phase, v1alpha1.RolloutProgressing)

	set = f.runUntil(20, time.Minute, completed)
	assert.Equal(t, set.Status.Rollout.Phase, v1alpha1.RolloutCompleted)
	assert.Equal(t, string(f.talos.node(workerAddr).persisted), "resolved:cfg-w1")
	calls := f.talos.callLog()
	assert.Equal(t, count(calls, "DryRun 10.0.0.2"), 1)
	assert.Equal(t, count(calls, "ApplyTry 10.0.0.2"), 1)
	assert.Equal(t, count(calls, "Apply 10.0.0.2 NoReboot"), 1)
}

func TestRealDecideStagedApplyIsVerifiedBeforeReboot(t *testing.T) {
	f := newFixture(t)
	f.r.Decide = rollout.Decide
	f.nodes[1].Tokenized = []byte("cfg-w1-reboot")
	f.fetcher.set("rev1", f.nodes)
	digest := f.desiredDigest()
	f.updateSet(func(s *v1alpha1.MachineConfigSet) {
		s.Spec.Mode = v1alpha1.ModeReconcile
		s.Spec.Rollout.ApprovedReboot = &v1alpha1.RebootApproval{Digest: digest}
	})
	f.kube.drain = kubernetes.DrainResult{Done: true}
	// The first staged apply fails; the second lands.
	f.talos.failOp(string(talos.ApplyStaged), fmt.Errorf("node 10.0.0.2: apply configuration: connection reset"))
	var persistedAtReboot []byte
	f.talos.onReboot = func(n *fakeTalosNode) { persistedAtReboot = bytes.Clone(n.persisted) }

	stageFailed := false
	set := f.runUntil(60, 20*time.Second, func(set *v1alpha1.MachineConfigSet) bool {
		if w := nodeStatus(set, "w1"); w != nil && w.LastAction != nil &&
			w.LastAction.Type == string(rollout.ActionApplyStaged) && w.LastAction.Error != "" {
			stageFailed = true
			f.talos.clearOp(string(talos.ApplyStaged))
		}
		return completed(set)
	})
	assert.True(t, stageFailed, "the failed stage is recorded in status")
	require.NotNil(t, set.Status.Rollout)
	assert.Equal(t, set.Status.Rollout.Phase, v1alpha1.RolloutCompleted)
	assert.Equal(t, set.Status.LastAppliedDigest, digest)

	calls := f.talos.callLog()
	assert.Equal(t, count(calls, "DryRun 10.0.0.2"), 1)
	assert.Equal(t, count(calls, "Apply 10.0.0.2 Staged"), 2)
	assert.Equal(t, count(calls, "Reboot 10.0.0.2"), 1)
	assert.Equal(t, count(calls, "ApplyTry 10.0.0.2"), 0, "a reboot change is never tried")
	assert.Equal(t, count(calls, "Apply 10.0.0.2 NoReboot"), 0)
	assert.Less(t, lastIndex(calls, "Apply 10.0.0.2 Staged"), lastIndex(calls, "Reboot 10.0.0.2"),
		"the reboot follows the stage that landed")
	assert.Equal(t, string(persistedAtReboot), "resolved:cfg-w1-reboot", "the persisted slot matched when the reboot was issued")

	w := f.talos.node(workerAddr)
	assert.Equal(t, string(w.active), "resolved:cfg-w1-reboot")
	assert.Equal(t, w.bootID, "boot-w1-rebooted")
	kcalls := f.kube.callLog()
	assert.Equal(t, kcalls[:2], []string{"Cordon w1", "DrainStep w1"})
	assert.Equal(t, kcalls[len(kcalls)-1], "Uncordon w1")

	ws := nodeStatus(set, "w1")
	require.NotNil(t, ws)
	assert.Equal(t, ws.Phase, v1alpha1.NodeInSync)
	assert.False(t, ws.CordonedByController)
	assert.Equal(t, ws.RebootCount, int32(0))
	assert.True(t, ws.PersistedInSync)
}
