package controller

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
	"github.com/containdk/talos-machineconfig-controller/internal/rollout"
	"github.com/containdk/talos-machineconfig-controller/internal/talos"
)

func approvalRequired(reason string) func(*v1alpha1.MachineConfigSet) bool {
	return func(set *v1alpha1.MachineConfigSet) bool {
		c := condition(set, v1alpha1.ConditionApprovalRequired)
		return c != nil && c.Reason == reason
	}
}

// driftWorker puts the worker back on the configuration it ran before the
// reboot-requiring change, as drift or a hand edit would.
func (f *fixture) driftWorker() {
	f.talos.mu.Lock()
	f.talos.nodes[workerAddr].set([]byte("resolved:cfg-w1"))
	f.talos.mu.Unlock()
}

// Scenario 1 of the approval runs: a rollout that completed under an
// approval becomes due again with the same digest; the controller asks for a
// new approval rather than reboot the node again.
func TestScenarioApprovalIsNotReusedAfterDrift(t *testing.T) {
	f := newFixture(t)
	f.needsRebootOn(1)
	f.realDecide()

	set := f.runUntil(60, 20*time.Second, completed)
	require.Equal(t, v1alpha1.RolloutCompleted, rolloutPhase(t, set))
	claim := set.Status.Rollout.Approval
	require.NotNil(t, claim, "the run records the approval it used")
	assert.Equal(t, f.desiredDigest(), claim.Digest)
	want := fmt.Sprintf("%s\n%s %s\n", approvalHeader, claim.Digest, claim.Run)
	assert.Equal(t, want, f.talos.metaValue(workerAddr, approvalMetaKey), "recorded on the rebooted node")
	assert.Equal(t, want, f.talos.metaValue(cpAddr, approvalMetaKey), "and on the other nodes")
	assert.True(t, hasEvent(f.events(), "Normal "+rollout.ReasonApprovalUsed+" run "+claim.Run))
	require.Equal(t, 1, count(f.talos.callLog(), "Reboot 10.0.0.2"))

	f.driftWorker()
	f.advance(time.Hour)
	set = f.runUntil(20, 20*time.Second, nodePhase(v1alpha1.NodeAwaitingApproval, "w1"))
	assert.True(t, approvalRequired(rollout.ReasonApprovalUsed)(set))
	w := nodeStatus(set, "w1")
	require.NotNil(t, w)
	assert.Equal(t, v1alpha1.NodeAwaitingApproval, w.Phase)
	assert.Contains(t, w.Message, "was used by run "+claim.Run)
	for range 5 {
		f.advance(time.Minute)
		f.mustReconcile()
	}
	assert.Equal(t, 1, count(f.talos.callLog(), "Reboot 10.0.0.2"), "the used approval reboots nothing")
	assert.False(t, f.kube.isCordoned("w1"))

	f.updateSet(func(s *v1alpha1.MachineConfigSet) { s.Spec.Rollout.ApprovedReboot.ID = "after-drift" })
	set = f.runUntil(60, 20*time.Second, completed)
	require.Equal(t, v1alpha1.RolloutCompleted, rolloutPhase(t, set))
	assert.Equal(t, 2, count(f.talos.callLog(), "Reboot 10.0.0.2"))
	assert.Equal(t, "after-drift", set.Status.Rollout.Approval.ID)
	assert.Contains(t, f.talos.metaValue(workerAddr, approvalMetaKey), set.Status.Rollout.Approval.Run+" after-drift\n")
}

// Scenario 2 of the approval runs: the cluster that holds the status is
// restored to a snapshot taken before the approval was used, and the
// controller restarts with the approval still in Git. The record on the
// nodes keeps it from starting the run again.
func TestScenarioApprovalIsNotReusedAfterEtcdRestore(t *testing.T) {
	f := newFixture(t)
	f.needsRebootOn(1)
	approval := f.get(setName).Spec.Rollout.ApprovedReboot
	f.updateSet(func(s *v1alpha1.MachineConfigSet) { s.Spec.Rollout.ApprovedReboot = nil })
	f.realDecide()

	set := f.runUntil(20, 10*time.Second, nodePhase(v1alpha1.NodeAwaitingApproval, "w1"))
	require.Equal(t, v1alpha1.NodeAwaitingApproval, nodeStatus(set, "w1").Phase)
	snapshot := set.Status.DeepCopy()

	f.updateSet(func(s *v1alpha1.MachineConfigSet) { s.Spec.Rollout.ApprovedReboot = approval })
	set = f.runUntil(60, 20*time.Second, completed)
	require.Equal(t, v1alpha1.RolloutCompleted, rolloutPhase(t, set))
	require.Equal(t, 1, count(f.talos.callLog(), "Reboot 10.0.0.2"))

	// The restore: status goes back to the snapshot and the controller
	// restarts. The node differs again, so the old run would reboot it.
	f.setStatus(func(st *v1alpha1.MachineConfigSetStatus) { *st = *snapshot })
	f.restart()
	f.driftWorker()
	f.events()

	set = f.runUntil(10, 20*time.Second, approvalRequired(rollout.ReasonApprovalUsed))
	c := condition(set, v1alpha1.ConditionApprovalRequired)
	require.NotNil(t, c)
	assert.Equal(t, rollout.ReasonApprovalUsed, c.Reason)
	for range 10 {
		f.advance(time.Minute)
		f.mustReconcile()
	}
	set = f.get(setName)
	assert.Equal(t, v1alpha1.NodeAwaitingApproval, nodeStatus(set, "w1").Phase)
	assert.Nil(t, set.Status.Rollout.Approval)
	assert.Equal(t, 1, count(f.talos.callLog(), "Reboot 10.0.0.2"), "the restored run reboots nothing")
	assert.Equal(t, 1, count(f.kube.callLog(), "Cordon w1"))
}

// A disruptive action whose approval use cannot be recorded on the node does
// not run.
func TestScenarioApprovalRecordFailureStopsTheDrain(t *testing.T) {
	f := newFixture(t)
	f.needsRebootOn(1)
	f.realDecide()
	f.talos.failOp(opWriteMeta, fmt.Errorf("node 10.0.0.2: write meta key: %w", talos.ErrUnreachable))

	set := f.runUntil(10, 10*time.Second, func(s *v1alpha1.MachineConfigSet) bool {
		return s.Status.Rollout != nil && s.Status.Rollout.Approval != nil
	})
	require.NotNil(t, set.Status.Rollout.Approval)
	for range 3 {
		f.advance(10 * time.Second)
		f.mustReconcile()
	}
	assert.NotContains(t, f.kube.callLog(), "Cordon w1")
	assert.Contains(t, nodeStatus(f.get(setName), "w1").Message, "recording the use of the approval on the node")

	f.talos.clearOp(opWriteMeta)
	set = f.runUntil(60, 20*time.Second, completed)
	assert.Equal(t, v1alpha1.RolloutCompleted, rolloutPhase(t, set))
}

// A META key that holds another tool's value is never overwritten.
func TestScenarioForeignApprovalKeyPauses(t *testing.T) {
	f := newFixture(t)
	f.needsRebootOn(1)
	f.talos.mu.Lock()
	f.talos.nodes[workerAddr].meta = map[uint8]string{approvalMetaKey: "someone else's"}
	f.talos.mu.Unlock()
	f.realDecide()

	set := f.runUntil(20, 10*time.Second, stalledWith(rollout.ReasonApprovalRecord))
	assert.Equal(t, v1alpha1.NodePaused, nodeStatus(set, "w1").Phase)
	assert.Equal(t, "someone else's", f.talos.metaValue(workerAddr, approvalMetaKey))
	assert.NotContains(t, f.kube.callLog(), "Cordon w1")
}

// A rollout paused by a dry run the node rejected is replaced by the revision
// that fixes the configuration.
func TestScenarioNewerRevisionReplacesRejectedRollout(t *testing.T) {
	f := newFixture(t)
	f.talos.nodes[workerAddr].set([]byte("old"))
	f.talos.failOp(opDryRun, fmt.Errorf("%w: node 10.0.0.2: apply configuration: InvalidArgument: machine.network: field invalid", talos.ErrRejected))
	f.realDecide()

	set := f.runUntil(10, 10*time.Second, stalledWith(rollout.ReasonDryRunRejected))
	require.Equal(t, v1alpha1.NodePaused, nodeStatus(set, "w1").Phase)
	pinned := set.Status.Rollout.Digest

	f.talos.clearOp(opDryRun)
	next := testNodes()
	next[1].Tokenized = []byte("cfg-w1-fixed")
	f.fetcher.set("rev2", next)
	createGitRepository(t, f.ns, "repo", "rev2")

	f.advance(time.Minute)
	set = f.runUntil(30, 10*time.Second, func(s *v1alpha1.MachineConfigSet) bool {
		return completed(s) && s.Status.Rollout.Revision == "rev2"
	})
	require.NotNil(t, set.Status.Rollout)
	assert.Equal(t, "rev2", set.Status.Rollout.Revision)
	assert.NotEqual(t, pinned, set.Status.LastAppliedDigest)
	assert.Equal(t, "resolved:cfg-w1-fixed", string(f.talos.node(workerAddr).persisted))
	assert.True(t, hasEvent(f.events(), "Normal "+rollout.ReasonRolloutReplaced+" revision rev2 replaces the rollout of rev1"))
	assert.Equal(t, 0, count(f.talos.callLog(), "Apply 10.0.0.2 NoReboot resolved:cfg-w1"))
}
