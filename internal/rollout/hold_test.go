package rollout

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
)

const heldBySpec = "spec.rollout.heldNodes"

var held = v1alpha1.NodeHeld

// activeRollout is the status of a rollout of digestA in progress.
func activeRollout(nodes ...v1alpha1.NodeStatus) v1alpha1.MachineConfigSetStatus {
	start := metav1.NewTime(t0.Add(-time.Hour))
	for i := range nodes {
		nodes[i].PhaseStartTime = &start
	}
	return v1alpha1.MachineConfigSetStatus{
		Rollout: &v1alpha1.RolloutStatus{Revision: "rev-1", Digest: digestA, Phase: progressing, StartedAt: &start},
		Nodes:   nodes,
	}
}

func dryRunAccepted() *v1alpha1.NodeAction {
	return &v1alpha1.NodeAction{Type: string(ActionDryRun), Attempt: 1, IssuedAt: metav1.NewTime(t0.Add(-time.Minute)), Acknowledged: true}
}

func reasons(d Decision) []string {
	var out []string
	for _, e := range d.Events {
		out = append(out, e.Reason)
	}
	return out
}

func TestHeldNodeIsLeftOutOfANewRollout(t *testing.T) {
	in := newInput([]DesiredNode{worker("w1"), worker("w2")}, map[string]Observation{"w1": live(), "w2": live()})
	in.Held = map[string]string{"w1": heldBySpec}

	d := Decide(in)

	assert.Equal(t, held, node(t, d, "w1").Phase)
	assert.Equal(t, pending, node(t, d, "w2").Phase)
	assert.Equal(t, []Action{act(ActionPin, "")}, d.Actions)
	assert.Equal(t, []string{ReasonNodeHeld, ReasonRolloutStarted}, reasons(d))
	assert.Contains(t, node(t, d, "w1").Message, "held by spec.rollout.heldNodes")
	assert.Contains(t, node(t, d, "w1").Message, "path(s) differ")

	in.Status, in.Now = d.Status, in.Now.Add(5*time.Second)
	d = Decide(in)

	assert.Equal(t, []Action{act(ActionDryRun, "w2")}, d.Actions, "the next node starts; the held one gets nothing")
	assert.Equal(t, held, node(t, d, "w1").Phase)
	assert.Equal(t, "w2", d.Status.Rollout.CurrentNode)
	assert.Empty(t, reasons(d), "a hold already reported is not reported again")
}

func TestOnlyHeldNodesDifferStartsNoRollout(t *testing.T) {
	in := newInput([]DesiredNode{worker("w1"), worker("w2")}, map[string]Observation{"w1": live(), "w2": healthy()})
	in.Held = map[string]string{"w1": heldBySpec}

	d := Decide(in)

	assert.Nil(t, d.Status.Rollout)
	assert.Empty(t, d.Actions)
	assert.Equal(t, held, node(t, d, "w1").Phase)
	assert.Equal(t, inSync, node(t, d, "w2").Phase)
	assert.Empty(t, d.Status.LastAppliedRevision, "a held node that differs has not taken the revision")
	ready := cond(t, d, v1alpha1.ConditionReady)
	assert.Contains(t, ready.Message, "held: w1")
}

func TestHeldNodeInSyncIsInSync(t *testing.T) {
	in := newInput([]DesiredNode{worker("w1")}, map[string]Observation{"w1": healthy()})
	in.Held = map[string]string{"w1": heldBySpec}

	d := Decide(in)

	assert.Equal(t, inSync, node(t, d, "w1").Phase)
	assert.Equal(t, "rev-1", d.Status.LastAppliedRevision)
}

func TestHoldTakesANodeOutOfAnActiveRollout(t *testing.T) {
	tests := []struct {
		name     string
		status   v1alpha1.NodeStatus
		wantHeld bool
	}{
		{name: "waiting in preflight", status: v1alpha1.NodeStatus{Name: "w1", Phase: preflight, LastAction: dryRunAccepted()}, wantHeld: true},
		{name: "awaiting approval", status: v1alpha1.NodeStatus{Name: "w1", Phase: awaitingAppr}, wantHeld: true},
		{name: "paused", status: v1alpha1.NodeStatus{Name: "w1", Phase: paused}, wantHeld: true},
		{name: "a try in flight finishes first", status: v1alpha1.NodeStatus{Name: "w1", Phase: verifying, Try: &v1alpha1.TryStatus{BootID: "boot-1"}}},
		{name: "a recorded reboot finishes first", status: v1alpha1.NodeStatus{Name: "w1", Phase: paused, BootID: "boot-1"}},
		{name: "draining finishes first", status: v1alpha1.NodeStatus{Name: "w1", Phase: draining}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := newInput([]DesiredNode{worker("w1"), worker("w2")}, map[string]Observation{"w1": needsReboot("machine.kernel.args"), "w2": live()})
			in.Status = activeRollout(tt.status, v1alpha1.NodeStatus{Name: "w2", Phase: pending})
			in.Held = map[string]string{"w1": heldBySpec}

			d := Decide(in)

			if !tt.wantHeld {
				assert.NotEqual(t, held, node(t, d, "w1").Phase)
				assert.Equal(t, "w1", d.Status.Rollout.CurrentNode)
				return
			}
			assert.Equal(t, held, node(t, d, "w1").Phase)
			assert.Equal(t, []Action{act(ActionDryRun, "w2")}, d.Actions, "the held node frees the rollout for the next one")
			assert.Contains(t, reasons(d), ReasonNodeHeld)
		})
	}
}

func TestRolloutCompletesAroundAHeldNodeAndRunsAgainOnRelease(t *testing.T) {
	in := newInput([]DesiredNode{worker("w1"), worker("w2")}, map[string]Observation{"w1": live(), "w2": healthy()})
	in.Status = activeRollout(
		v1alpha1.NodeStatus{Name: "w1", Phase: held},
		v1alpha1.NodeStatus{Name: "w2", Phase: completed},
	)
	in.Held = map[string]string{"w1": heldBySpec}

	d := Decide(in)

	require.NotNil(t, d.Status.Rollout)
	assert.Equal(t, rolloutDone, d.Status.Rollout.Phase)
	assert.Contains(t, d.Status.Rollout.Message, "held, waiting for the hold to be removed: w1")
	assert.Equal(t, held, node(t, d, "w1").Phase)

	in.Status, in.Now, in.Held = d.Status, in.Now.Add(time.Minute), nil
	d = Decide(in)

	require.NotNil(t, d.Status.Rollout)
	assert.Equal(t, progressing, d.Status.Rollout.Phase, "a released node that differs starts a rollout")
	assert.Equal(t, pending, node(t, d, "w1").Phase)
	assert.Equal(t, inSync, node(t, d, "w2").Phase)
}

func TestReleasedNodeRejoinsAnActiveRollout(t *testing.T) {
	in := newInput([]DesiredNode{worker("w1"), worker("w2")}, map[string]Observation{"w1": live(), "w2": live()})
	in.Status = activeRollout(
		v1alpha1.NodeStatus{Name: "w1", Phase: held},
		v1alpha1.NodeStatus{Name: "w2", Phase: preflight},
	)

	d := Decide(in)

	assert.Equal(t, pending, node(t, d, "w1").Phase)
	assert.Contains(t, reasons(d), ReasonNodeReleased)
	assert.Equal(t, "w2", d.Status.Rollout.CurrentNode, "the node in progress keeps going")
}

func TestUnavailableHeldNodeStillCountsAgainstTheBudget(t *testing.T) {
	in := newInput([]DesiredNode{worker("w1"), worker("w2")}, map[string]Observation{"w1": live(), "w2": live()})
	in.Status = activeRollout(
		v1alpha1.NodeStatus{Name: "w1", Phase: held},
		v1alpha1.NodeStatus{Name: "w2", Phase: preflight, LastAction: dryRunAccepted()},
	)
	in.Held = map[string]string{"w1": heldBySpec}
	in.Cluster.Unavailable = []string{"w1"}

	d := Decide(in)

	assert.Empty(t, d.Actions)
	assert.Equal(t, preflight, node(t, d, "w2").Phase)
	assert.Contains(t, node(t, d, "w2").Message, "waiting for the disruption budget: 1 of 1 already unavailable: w1")
}

func TestHeldNodeIsNotReportedInDiffOnly(t *testing.T) {
	in := newInput([]DesiredNode{worker("w1"), worker("w2")}, map[string]Observation{"w1": live(), "w2": live()})
	in.Mode = v1alpha1.ModeDiffOnly
	in.Held = map[string]string{"w1": heldBySpec}

	d := Decide(in)

	assert.Equal(t, held, node(t, d, "w1").Phase)
	assert.Equal(t, outOfSync, node(t, d, "w2").Phase)
	ready := cond(t, d, v1alpha1.ConditionReady)
	assert.Contains(t, ready.Message, "1 node(s) differ")
}
