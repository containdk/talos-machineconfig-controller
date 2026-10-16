package rollout

import (
	"testing"
	"time"

	"github.com/neticdk/go-stdlib/assert"
	"github.com/neticdk/go-stdlib/require"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
)

// acknowledge marks the node's last action as accepted by Talos, as the
// controller does after the call returns.
func acknowledge(name string) func(in *Input) {
	return func(in *Input) {
		for i := range in.Status.Nodes {
			if in.Status.Nodes[i].Name == name && in.Status.Nodes[i].LastAction != nil {
				la := *in.Status.Nodes[i].LastAction
				la.Acknowledged = true
				in.Status.Nodes[i].LastAction = &la
			}
		}
	}
}

func lastAction(t *testing.T, d Decision, name string) *v1alpha1.NodeAction {
	t.Helper()
	la := node(t, d, name).LastAction
	require.NotNil(t, la)
	return la
}

// A crash after the status recording Applying was persisted but before the try
// ran leaves the node out of sync. The try is issued again, not timed out.
func TestTryIsRetriedAfterAnInterruption(t *testing.T) {
	in := newInput([]DesiredNode{worker("w1")}, map[string]Observation{"w1": live()})
	d := startNode(t, &in)
	require.Equal(t, d.Actions, acts(try("w1")))
	assert.Equal(t, lastAction(t, d, "w1").Attempt, int32(1))

	// The process died before the try ran: nothing changed on the node.
	in.Status = d.Status
	in.Now = in.Now.Add(5 * time.Second)
	d = Decide(in)
	assert.Equal(t, len(d.Actions), 0, "too early to retry")

	in.Status = d.Status
	in.Now = in.Now.Add(15 * time.Second)
	d = Decide(in)
	assert.Equal(t, d.Actions, acts(try("w1")))
	assert.Equal(t, lastAction(t, d, "w1").Attempt, int32(2))

	in.Status = d.Status
	in.Now = in.Now.Add(5 * time.Second)
	in.Nodes["w1"] = tried()
	d = Decide(in)
	assert.Equal(t, node(t, d, "w1").Phase, v1alpha1.NodeVerifying)
}

func TestTryFailsAfterItsAttempts(t *testing.T) {
	in := newInput([]DesiredNode{worker("w1")}, map[string]Observation{"w1": live()})
	d := startNode(t, &in)
	tries := 1
	for range 5 {
		in.Status = d.Status
		in.Now = in.Now.Add(20 * time.Second)
		d = Decide(in)
		tries += count([]Decision{d}, ActionApplyTry, "w1")
	}
	assert.Equal(t, tries, maxApplyAttempts)
	assert.Equal(t, node(t, d, "w1").Phase, v1alpha1.NodeFailed)
	assert.Contains(t, node(t, d, "w1").Message, "try did not take effect after 3 attempts")
}

// An acknowledged try is not issued again while the node may still be
// activating it; only the health timeout ends the wait.
func TestAnAcknowledgedTryWaitsForTheObservation(t *testing.T) {
	in := newInput([]DesiredNode{worker("w1")}, map[string]Observation{"w1": live()})
	d := startNode(t, &in)
	require.Equal(t, d.Actions, acts(try("w1")))
	in.Status = d.Status
	acknowledge("w1")(&in)
	for range 5 {
		in.Now = in.Now.Add(time.Minute)
		d = Decide(in)
		assert.Equal(t, len(d.Actions), 0)
		assert.Equal(t, node(t, d, "w1").Phase, v1alpha1.NodeApplying)
		assert.Contains(t, node(t, d, "w1").Message, "waiting for the try to take effect")
		in.Status = d.Status
	}
	in.Now = in.Now.Add(5 * time.Minute)
	d = Decide(in)
	assert.Equal(t, node(t, d, "w1").Phase, v1alpha1.NodeFailed)
}

// committingInput drives a live rollout to Committing with the commit issued once.
func committingInput(t *testing.T) Input {
	t.Helper()
	in := newInput([]DesiredNode{worker("w1")}, map[string]Observation{"w1": live()})
	d := startNode(t, &in)
	require.Equal(t, d.Actions, acts(try("w1")))
	in.Status, in.Now = d.Status, in.Now.Add(5*time.Second)
	in.Nodes["w1"] = tried()
	d = Decide(in)
	require.Equal(t, node(t, d, "w1").Phase, v1alpha1.NodeVerifying)
	in.Status, in.Now = d.Status, in.Now.Add(30*time.Second)
	d = Decide(in)
	require.Equal(t, d.Actions, acts(act(ActionCommit, "w1")))
	in.Status = d.Status
	return in
}

func TestCommitIsRetriedAfterAnInterruption(t *testing.T) {
	in := committingInput(t)
	in.Now = in.Now.Add(5 * time.Second)
	d := Decide(in)
	assert.Equal(t, len(d.Actions), 0, "too early to retry")
	assert.Equal(t, node(t, d, "w1").Phase, v1alpha1.NodeCommitting)

	in.Status = d.Status
	in.Now = in.Now.Add(15 * time.Second)
	d = Decide(in)
	assert.Equal(t, d.Actions, acts(act(ActionCommit, "w1")))
	assert.Equal(t, lastAction(t, d, "w1").Attempt, int32(2))

	in.Status = d.Status
	in.Now = in.Now.Add(5 * time.Second)
	in.Nodes["w1"] = healthy()
	d = Decide(in)
	assert.Equal(t, node(t, d, "w1").Phase, v1alpha1.NodeInSync)
	assert.Equal(t, d.Status.Rollout.Phase, v1alpha1.RolloutCompleted)
}

func TestCommitFailsAfterItsAttempts(t *testing.T) {
	in := committingInput(t)
	commits := 1
	for range 5 {
		in.Now = in.Now.Add(20 * time.Second)
		d := Decide(in)
		commits += count([]Decision{d}, ActionCommit, "w1")
		in.Status = d.Status
	}
	assert.Equal(t, commits, maxApplyAttempts)
	assert.Equal(t, in.Status.Nodes[0].Phase, v1alpha1.NodeFailed)
	assert.Contains(t, in.Status.Nodes[0].Message, "commit did not take effect after 3 attempts")
}

// A dry run that is never recorded as answered is issued again, since it
// changes nothing on the node, and gives up after the attempt cap.
func TestDryRunIsReissuedThenFails(t *testing.T) {
	in := newInput([]DesiredNode{worker("w1")}, map[string]Observation{"w1": live()})
	d := Decide(in)
	in.Status, in.Now = d.Status, in.Now.Add(5*time.Second)
	d = Decide(in)
	require.Equal(t, d.Actions, acts(act(ActionDryRun, "w1")))
	dryRuns := 1
	for range 5 {
		in.Status = d.Status
		in.Now = in.Now.Add(20 * time.Second)
		d = Decide(in)
		dryRuns += count([]Decision{d}, ActionDryRun, "w1")
	}
	assert.Equal(t, dryRuns, maxApplyAttempts)
	assert.Equal(t, count([]Decision{d}, ActionApplyTry, "w1"), 0)
	assert.Equal(t, node(t, d, "w1").Phase, v1alpha1.NodeFailed)
	assert.Contains(t, node(t, d, "w1").Message, "the dry run got no answer after 3 attempts")
}
