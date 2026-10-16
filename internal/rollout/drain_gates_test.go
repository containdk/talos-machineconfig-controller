package rollout

import (
	"testing"
	"time"

	"github.com/neticdk/go-stdlib/assert"
	"github.com/neticdk/go-stdlib/require"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
)

// drainingInput drives a disruptive rollout into Draining with one eviction
// step issued and the node cordoned.
func drainingInput(t *testing.T) Input {
	t.Helper()
	in := disruptiveInput()
	d := startNode(t, &in)
	require.Equal(t, d.Actions, acts(act(ActionCordon, "w1"), act(ActionDrainStep, "w1")))
	in.Status = d.Status
	obs(&in, "w1", func(o *Observation) { o.Unschedulable = true })
	return in
}

// stagingInput drives a disruptive rollout into Staging with the stage issued.
func stagingInput(t *testing.T) Input {
	t.Helper()
	in := drainingInput(t)
	in.Now = in.Now.Add(5 * time.Second)
	obs(&in, "w1", func(o *Observation) { o.DrainDone = true })
	d := Decide(in)
	require.Equal(t, d.Actions, acts(act(ActionApplyStaged, "w1")))
	in.Status = d.Status
	in.Nodes["w1"] = staged(in.Nodes["w1"])
	obs(&in, "w1", func(o *Observation) { o.Unschedulable, o.DrainDone = true, true })
	return in
}

var gateChanges = []struct {
	name   string
	change func(in *Input)
	want   v1alpha1.NodePhase
	action []Action
}{
	{name: "approval withdrawn", change: func(in *Input) { in.ApprovedDigest = "" }, want: v1alpha1.NodeAwaitingApproval},
	{name: "rebootPolicy Never", change: func(in *Input) { in.Policy.RebootPolicy = v1alpha1.RebootPolicyNever }, want: v1alpha1.NodePaused},
	{name: "lease lost", change: func(in *Input) { in.Cluster.HoldsLease = false }, action: acts(act(ActionAcquireLease, ""))},
	{name: "quorum lost", change: func(in *Input) { in.Cluster.EtcdHealthyMembers = 1 }},
	{name: "budget exhausted", change: func(in *Input) { in.Cluster.Unavailable = []string{"w9"} }},
	{name: "health checks failing", change: func(in *Input) { in.Cluster.ChecksPassing = false }},
}

// Every eviction is a disruption, so a drain in progress stops as soon as a
// reboot gate closes.
func TestDrainStepsStopWhenAGateCloses(t *testing.T) {
	for _, tt := range gateChanges {
		t.Run(tt.name, func(t *testing.T) {
			in := drainingInput(t)
			in.Now = in.Now.Add(5 * time.Second)
			tt.change(&in)
			d := Decide(in)
			assert.Equal(t, d.Actions, tt.action)
			assert.Equal(t, count([]Decision{d}, ActionDrainStep, "w1"), 0)
			assert.Equal(t, count([]Decision{d}, ActionCordon, "w1"), 0)
			want := tt.want
			if want == "" {
				want = v1alpha1.NodeDraining
			}
			assert.Equal(t, node(t, d, "w1").Phase, want)
			assert.True(t, node(t, d, "w1").CordonedByController, "the cordon is kept")
		})
	}

	t.Run("a cordon lost mid-drain is restored only behind the gates", func(t *testing.T) {
		in := drainingInput(t)
		in.Now = in.Now.Add(5 * time.Second)
		in.ApprovedDigest = ""
		obs(&in, "w1", func(o *Observation) { o.Unschedulable = false })
		d := Decide(in)
		assert.Equal(t, len(d.Actions), 0)
		assert.Equal(t, node(t, d, "w1").Phase, v1alpha1.NodeAwaitingApproval)
	})
}

// A staged node that was uncordoned is drained again, but only behind the gates.
func TestStagedNodeUncordonedIsRedrainedBehindTheGates(t *testing.T) {
	for _, tt := range gateChanges {
		t.Run(tt.name, func(t *testing.T) {
			in := stagingInput(t)
			in.Now = in.Now.Add(5 * time.Second)
			obs(&in, "w1", func(o *Observation) { o.Unschedulable = false })
			tt.change(&in)
			d := Decide(in)
			assert.Equal(t, d.Actions, tt.action)
			assert.Equal(t, count([]Decision{d}, ActionCordon, "w1"), 0)
			assert.Equal(t, count([]Decision{d}, ActionDrainStep, "w1"), 0)
			assert.Equal(t, count([]Decision{d}, ActionReboot, "w1"), 0)
		})
	}

	t.Run("gates pass: cordoned and drained again", func(t *testing.T) {
		in := stagingInput(t)
		in.Now = in.Now.Add(5 * time.Second)
		obs(&in, "w1", func(o *Observation) { o.Unschedulable = false })
		d := Decide(in)
		assert.Equal(t, d.Actions, acts(act(ActionCordon, "w1"), act(ActionDrainStep, "w1")))
		assert.Equal(t, node(t, d, "w1").Phase, v1alpha1.NodeDraining)
	})
}

// A node that refused the bytes stays paused with unchanged inputs; only a
// resume runs the dry run again.
func TestRejectionPauseIsLatchedUntilResume(t *testing.T) {
	in := newInput([]DesiredNode{worker("w1")}, map[string]Observation{"w1": live()})
	d := startNode(t, &in)
	require.Equal(t, d.Actions, acts(try("w1")))
	in.Status = *d.Status.DeepCopy()
	reject("w1", "machine.sysctls: invalid value")(&in)
	in.Now = in.Now.Add(20 * time.Second)
	d = Decide(in)
	require.Equal(t, node(t, d, "w1").Phase, v1alpha1.NodePaused)

	for range 3 {
		in.Status = d.Status
		in.Now = in.Now.Add(time.Minute)
		d = Decide(in)
		assert.Equal(t, len(d.Actions), 0)
		assert.Equal(t, node(t, d, "w1").Phase, v1alpha1.NodePaused)
		assert.Equal(t, cond(t, d, v1alpha1.ConditionStalled).Reason, ReasonConfigRejected)
		assert.Equal(t, d.Status.Rollout.Phase, v1alpha1.RolloutPaused)
	}

	in.Status = d.Status
	in.Now = in.Now.Add(time.Minute)
	in.ResumeRequested = true
	d = Decide(in)
	assert.Equal(t, d.Actions, acts(act(ActionDryRun, "w1")))
	assert.Equal(t, node(t, d, "w1").Phase, v1alpha1.NodePreflight)
	assert.False(t, lastAction(t, d, "w1").Rejected)
}
