package rollout

import (
	"testing"
	"time"

	"github.com/neticdk/go-stdlib/assert"
	"github.com/neticdk/go-stdlib/require"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
)

// A transport failure of the dry run is retried; only a rejection pauses.
func TestDryRunTransientFailureIsRetried(t *testing.T) {
	in := newInput([]DesiredNode{worker("w1")}, map[string]Observation{"w1": live()})
	d := Decide(in)
	in.Status, in.Now = d.Status, in.Now.Add(5*time.Second)
	d = Decide(in)
	require.Equal(t, d.Actions, acts(act(ActionDryRun, "w1")))

	in.Status = *d.Status.DeepCopy()
	transientError("w1", "node 10.0.0.2: talos api unreachable")(&in)
	in.Now = in.Now.Add(5 * time.Second)
	d = Decide(in)
	assert.Equal(t, len(d.Actions), 0, "too early to retry")
	assert.Equal(t, node(t, d, "w1").Phase, v1alpha1.NodePreflight)

	in.Status = d.Status
	in.Now = in.Now.Add(15 * time.Second)
	d = Decide(in)
	assert.Equal(t, d.Actions, acts(act(ActionDryRun, "w1")))
	assert.Equal(t, lastAction(t, d, "w1").Attempt, int32(2))
	assert.Equal(t, cond(t, d, v1alpha1.ConditionStalled).Status, condFalse)

	// Three transport failures fail the node for an operator to look at.
	in.Status = *d.Status.DeepCopy()
	transientError("w1", "node 10.0.0.2: talos api unreachable")(&in)
	in.Now = in.Now.Add(20 * time.Second)
	d = Decide(in)
	require.Equal(t, d.Actions, acts(act(ActionDryRun, "w1")))
	in.Status = *d.Status.DeepCopy()
	transientError("w1", "node 10.0.0.2: talos api unreachable")(&in)
	in.Now = in.Now.Add(20 * time.Second)
	d = Decide(in)
	assert.Equal(t, node(t, d, "w1").Phase, v1alpha1.NodeFailed)
	assert.Contains(t, node(t, d, "w1").Message, "3 attempts")
}

// A try the node refuses is not repeated: the same bytes cannot pass later.
func TestRejectedTryPausesInsteadOfRetrying(t *testing.T) {
	in := newInput([]DesiredNode{worker("w1")}, map[string]Observation{"w1": live()})
	d := startNode(t, &in)
	require.Equal(t, d.Actions, acts(try("w1")))

	in.Status = *d.Status.DeepCopy()
	reject("w1", "machine.sysctls: invalid value")(&in)
	in.Now = in.Now.Add(20 * time.Second)
	d = Decide(in)
	assert.Equal(t, count([]Decision{d}, ActionApplyTry, "w1"), 0)
	assert.Equal(t, node(t, d, "w1").Phase, v1alpha1.NodePaused)
	assert.Equal(t, cond(t, d, v1alpha1.ConditionStalled).Reason, ReasonConfigRejected)
	assert.Contains(t, node(t, d, "w1").Message, "rejected the try")
}

// The second drain of a reboot re-issue evicts pods, so it waits for the same
// gates as the reboot itself.
func TestRebootReissueChecksGatesBeforeDraining(t *testing.T) {
	tests := []struct {
		name   string
		change func(in *Input)
		want   v1alpha1.NodePhase
		action []Action
	}{
		{
			name:   "approval withdrawn",
			change: func(in *Input) { in.ApprovedDigest = "" },
			want:   v1alpha1.NodeAwaitingApproval,
		},
		{
			name:   "lease lost",
			change: func(in *Input) { in.Cluster.HoldsLease = false },
			want:   v1alpha1.NodeRebooting,
			action: acts(act(ActionAcquireLease, "")),
		},
		{
			name:   "quorum lost",
			change: func(in *Input) { in.Cluster.EtcdHealthyMembers = 1 },
			want:   v1alpha1.NodeRebooting,
		},
		{
			name:   "budget exhausted",
			change: func(in *Input) { in.Cluster.Unavailable = []string{"w9"} },
			want:   v1alpha1.NodeRebooting,
		},
		{
			name:   "controller moved onto the node",
			change: func(in *Input) { in.Cluster.ControllerNode = "w1" },
			want:   v1alpha1.NodePaused,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := rebootingInput(t)
			in.Now = in.Now.Add(3 * time.Minute)
			tt.change(&in)
			d := Decide(in)
			assert.Equal(t, d.Actions, tt.action)
			assert.Equal(t, count([]Decision{d}, ActionCordon, "w1"), 0)
			assert.Equal(t, count([]Decision{d}, ActionDrainStep, "w1"), 0)
			assert.Equal(t, node(t, d, "w1").Phase, tt.want)
		})
	}

	t.Run("gates pass: drains again", func(t *testing.T) {
		in := rebootingInput(t)
		in.Now = in.Now.Add(3 * time.Minute)
		d := Decide(in)
		assert.Equal(t, node(t, d, "w1").Phase, v1alpha1.NodeDraining)
		assert.Equal(t, d.Actions, acts(act(ActionDrainStep, "w1")))
	})
}
