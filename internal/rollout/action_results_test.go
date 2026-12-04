package rollout

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
)

// lastActionOf sets the node's LastAction in the input's status.
func lastActionOf(in *Input, name string, f func(n *v1alpha1.NodeStatus)) {
	for i := range in.Status.Nodes {
		if in.Status.Nodes[i].Name == name {
			f(&in.Status.Nodes[i])
		}
	}
}

func TestActionResultsFeedDecide(t *testing.T) {
	tests := []struct {
		name string
		// setup returns a rollout with the action issued on w1.
		setup  func(t *testing.T) Input
		change func(in *Input)
		after  time.Duration
		want   v1alpha1.NodePhase
		// wantMessage is part of the node's message.
		wantMessage string
		wantActions []Action
	}{
		{
			name:  "a rejected try pauses the node at once",
			setup: tryingInput,
			change: func(in *Input) {
				reject("w1", "machine.network: invalid")(in)
			},
			want:        paused,
			wantMessage: "the node rejected the try: machine.network: invalid",
		},
		{
			name:        "a failed try is retried after the delay",
			setup:       tryingInput,
			change:      transientError("w1", "connection reset"),
			after:       applyRetryDelay,
			want:        applying,
			wantActions: acts(try("w1")),
		},
		{
			name:   "a failed try waits for the delay",
			setup:  tryingInput,
			change: transientError("w1", "connection reset"),
			after:  time.Second,
			want:   applying,
		},
		{
			name:  "the last failed try fails the node at once",
			setup: tryingInput,
			change: func(in *Input) {
				transientError("w1", "connection reset")(in)
				lastActionOf(in, "w1", func(n *v1alpha1.NodeStatus) { n.LastAction.Attempt = maxApplyAttempts })
			},
			after:       time.Second,
			want:        failed,
			wantMessage: "try did not take effect after 3 attempts: connection reset",
		},
		{
			name:  "the last try still running is waited for",
			setup: tryingInput,
			change: func(in *Input) {
				lastActionOf(in, "w1", func(n *v1alpha1.NodeStatus) { n.LastAction.Attempt = maxApplyAttempts })
			},
			after: time.Second,
			want:  applying,
		},
		{
			name:  "the last failed dry run fails the node at once",
			setup: dryRunInput,
			change: func(in *Input) {
				transientError("w1", "connection reset")(in)
				lastActionOf(in, "w1", func(n *v1alpha1.NodeStatus) { n.LastAction.Attempt = maxApplyAttempts })
			},
			after:       time.Second,
			want:        failed,
			wantMessage: "the dry run did not succeed in 3 attempts: connection reset",
		},
		{
			name:  "a rejected stage pauses the node at once",
			setup: stagingInput,
			change: func(in *Input) {
				reject("w1", "disk not found")(in)
				obs(in, "w1", func(o *Observation) { o.PersistedInSync = false })
			},
			want:        paused,
			wantMessage: "the node rejected the stage: disk not found",
		},
		{
			name:  "the second failed reboot fails the node once the node shows it never rebooted",
			setup: rebootingInput,
			change: func(in *Input) {
				transientError("w1", "forfeiting etcd leadership: unavailable")(in)
				lastActionOf(in, "w1", func(n *v1alpha1.NodeStatus) { n.RebootCount = maxRebootAttempts })
			},
			after:       rebootRetryDelay,
			want:        failed,
			wantMessage: "the reboot failed 2 times and the node still runs the boot it had before: forfeiting etcd leadership: unavailable",
		},
		{
			name:  "the second failed reboot is not judged before the delay",
			setup: rebootingInput,
			change: func(in *Input) {
				transientError("w1", "unavailable")(in)
				lastActionOf(in, "w1", func(n *v1alpha1.NodeStatus) { n.RebootCount = maxRebootAttempts })
			},
			after: time.Minute,
			want:  rebooting,
		},
		{
			name:  "a failed reboot on a node that rebooted all the same goes on to verify it",
			setup: rebootingInput,
			change: func(in *Input) {
				transientError("w1", "connection reset")(in)
				lastActionOf(in, "w1", func(n *v1alpha1.NodeStatus) { n.RebootCount = maxRebootAttempts })
				in.Nodes["w1"] = healthy()
				obs(in, "w1", func(o *Observation) { o.BootID, o.Unschedulable = "boot-2", true })
			},
			after: rebootRetryDelay,
			want:  verifying,
		},
		{
			name:  "a reboot that failed without its error recorded waits for the timeout",
			setup: rebootingInput,
			change: func(in *Input) {
				lastActionOf(in, "w1", func(n *v1alpha1.NodeStatus) { n.RebootCount = maxRebootAttempts })
			},
			after: rebootRetryDelay,
			want:  rebooting,
		},
		{
			name:        "the first failed reboot goes back through the drain",
			setup:       rebootingInput,
			change:      transientError("w1", "unavailable"),
			after:       rebootRetryDelay,
			want:        draining,
			wantActions: acts(act(ActionDrainStep, "w1")),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := tt.setup(t)
			in.Now = in.Now.Add(tt.after)
			tt.change(&in)
			d := Decide(in)
			n := node(t, d, "w1")
			assert.Equal(t, tt.want, n.Phase)
			assert.Contains(t, n.Message, tt.wantMessage)
			if tt.wantActions != nil || tt.want == failed || tt.want == paused {
				assert.Equal(t, tt.wantActions, d.Actions)
			}
		})
	}
}

// tryingInput drives a live rollout to Applying with the try issued.
func tryingInput(t *testing.T) Input {
	t.Helper()
	in := newInput([]DesiredNode{worker("w1")}, map[string]Observation{"w1": live()})
	d := startNode(t, &in)
	require.Equal(t, acts(try("w1")), d.Actions)
	in.Status = d.Status
	return in
}

// dryRunInput drives a rollout to the dry run of w1, issued and not answered.
func dryRunInput(t *testing.T) Input {
	t.Helper()
	in := newInput([]DesiredNode{worker("w1")}, map[string]Observation{"w1": live()})
	d := Decide(in)
	in.Status, in.Now = d.Status, in.Now.Add(5*time.Second)
	d = Decide(in)
	require.Equal(t, acts(act(ActionDryRun, "w1")), d.Actions)
	in.Status = d.Status
	return in
}

func TestRejectedDryRunStaysPausedWithItsReason(t *testing.T) {
	in := dryRunInput(t)
	reject("w1", "unknown field")(&in)
	in.Now = in.Now.Add(time.Second)
	d := Decide(in)
	require.Equal(t, paused, node(t, d, "w1").Phase)
	assert.Equal(t, ReasonDryRunRejected, cond(t, d, v1alpha1.ConditionStalled).Reason)
	in.Status, in.Now = d.Status, in.Now.Add(time.Minute)
	d = Decide(in)
	assert.Empty(t, d.Actions, "a rejection is latched")
	assert.Equal(t, ReasonDryRunRejected, cond(t, d, v1alpha1.ConditionStalled).Reason)
}
