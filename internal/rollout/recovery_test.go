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

// A crash after the status recording Applying was persisted but before the apply
// ran leaves the node out of sync. The apply is issued again, not timed out.
func TestLiveApplyIsRetriedAfterAnInterruption(t *testing.T) {
	in := newInput([]DesiredNode{worker("w1")}, map[string]Observation{"w1": live()})
	d := decideTwice(t, in)
	require.Equal(t, d.Actions, acts(act(ActionApplyNoReboot, "w1")))
	assert.Equal(t, lastAction(t, d, "w1").Attempt, int32(1))

	// The process died before the apply ran: nothing changed on the node.
	in.Status = d.Status
	in.Now = in.Now.Add(5 * time.Second)
	d = Decide(in)
	assert.Equal(t, len(d.Actions), 0, "too early to retry")

	in.Status = d.Status
	in.Now = in.Now.Add(15 * time.Second)
	d = Decide(in)
	assert.Equal(t, d.Actions, acts(act(ActionApplyNoReboot, "w1")))
	assert.Equal(t, lastAction(t, d, "w1").Attempt, int32(2))

	in.Status = d.Status
	in.Now = in.Now.Add(5 * time.Second)
	obs(&in, "w1", func(o *Observation) { o.InSync = true })
	d = Decide(in)
	assert.Equal(t, node(t, d, "w1").Phase, v1alpha1.NodeVerifying)
}

func TestLiveApplyFailsAfterItsAttempts(t *testing.T) {
	in := newInput([]DesiredNode{worker("w1")}, map[string]Observation{"w1": live()})
	d := decideTwice(t, in)
	applies := 1
	for range 5 {
		in.Status = d.Status
		in.Now = in.Now.Add(20 * time.Second)
		d = Decide(in)
		applies += count([]Decision{d}, ActionApplyNoReboot, "w1")
	}
	assert.Equal(t, applies, maxApplyAttempts)
	assert.Equal(t, node(t, d, "w1").Phase, v1alpha1.NodeFailed)
	assert.Contains(t, node(t, d, "w1").Message, "live apply attempts")
}

func TestRebootReissue(t *testing.T) {
	// rebootingInput drives a disruptive rollout to Rebooting with boot-1 recorded.
	rebootingInput := func(t *testing.T) Input {
		t.Helper()
		in := disruptiveInput()
		d := decideTwice(t, in)
		in.Status, in.Now = d.Status, in.Now.Add(5*time.Second)
		obs(&in, "w1", func(o *Observation) { o.Unschedulable, o.DrainDone = true, true })
		d = Decide(in)
		require.Equal(t, d.Actions, acts(act(ActionApplyStaged, "w1"), act(ActionReboot, "w1")))
		in.Status = d.Status
		return in
	}

	tests := []struct {
		name    string
		after   time.Duration
		change  func(in *Input)
		reissue bool
	}{
		{name: "unacknowledged, same boot, healthy, after the delay", after: 3 * time.Minute, reissue: true},
		{name: "too early", after: 30 * time.Second},
		{name: "acknowledged", after: 3 * time.Minute, change: acknowledge("w1")},
		{
			name: "shutting down", after: 3 * time.Minute,
			change: func(in *Input) { obs(in, "w1", func(o *Observation) { o.TalosHealthy = false }) },
		},
		{
			name: "unreachable", after: 3 * time.Minute,
			change: func(in *Input) { obs(in, "w1", func(o *Observation) { o.TalosReachable = false }) },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := rebootingInput(t)
			in.Now = in.Now.Add(tt.after)
			if tt.change != nil {
				tt.change(&in)
			}
			d := Decide(in)
			if tt.reissue {
				assert.Equal(t, d.Actions, acts(act(ActionApplyStaged, "w1"), act(ActionReboot, "w1")))
				assert.Equal(t, lastAction(t, d, "w1").Attempt, int32(2))
				return
			}
			assert.Equal(t, count([]Decision{d}, ActionReboot, "w1"), 0)
		})
	}

	t.Run("never more than twice", func(t *testing.T) {
		in := rebootingInput(t)
		reboots := 1
		for range 4 {
			in.Now = in.Now.Add(3 * time.Minute)
			d := Decide(in)
			reboots += count([]Decision{d}, ActionReboot, "w1")
			in.Status = d.Status
		}
		assert.Equal(t, reboots, maxRebootAttempts)
	})
}
