package rollout

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
)

// newer is a revision of the source with another digest than the pinned one.
var newer = Desired{Revision: "rev-2", Digest: digestB}

// rejectedInput is a rollout of w1 and w2 paused because the node rejected
// w1's dry run, with w2 still pending.
func rejectedInput(t *testing.T) Input {
	t.Helper()
	in := newInput([]DesiredNode{worker("w1"), worker("w2")}, map[string]Observation{"w1": live(), "w2": live()})
	d := Decide(in)
	in.Status, in.Now = d.Status, in.Now.Add(5*time.Second)
	d = Decide(in)
	require.Equal(t, acts(act(ActionDryRun, "w1")), d.Actions)
	in.Status = d.Status
	reject("w1", "unknown field")(&in)
	in.Now = in.Now.Add(5 * time.Second)
	d = Decide(in)
	require.Equal(t, paused, node(t, d, "w1").Phase)
	in.Status, in.Now = d.Status, in.Now.Add(time.Minute)
	return in
}

// downgradeInput is a Talos upgrade rollout paused with TalosDowngrade.
func downgradeInput(t *testing.T) Input {
	t.Helper()
	in := upgradeInput("w1")
	obs(&in, "w1", func(o *Observation) { o.TalosVersion = "v1.14.9" })
	d := Decide(in)
	in.Status, in.Now = d.Status, in.Now.Add(5*time.Second)
	d = Decide(in)
	require.Equal(t, paused, node(t, d, "w1").Phase)
	require.Equal(t, ReasonTalosDowngrade, cond(t, d, v1alpha1.ConditionStalled).Reason)
	in.Status, in.Now = d.Status, in.Now.Add(time.Minute)
	return in
}

func TestNewerRevisionReplacesPausedRollout(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(t *testing.T) Input
		change  func(in *Input)
		replace bool
		// wantMessage is part of the rollout message when it is kept.
		wantMessage string
	}{
		{name: "a rejected dry run", setup: rejectedInput, replace: true},
		{name: "a Talos downgrade", setup: downgradeInput, replace: true},
		{
			name:   "without a newer revision",
			setup:  rejectedInput,
			change: func(in *Input) { in.Newer = Desired{} },
		},
		{
			name:   "a newer revision with the same digest",
			setup:  rejectedInput,
			change: func(in *Input) { in.Newer = Desired{Revision: "rev-2", Digest: digestA} },
		},
		{
			name:  "a pause the revision does not cause",
			setup: rejectedInput,
			change: func(in *Input) {
				// A resume lets w1 pass its dry run; rebooting it is disabled.
				in.Policy.RebootPolicy = v1alpha1.RebootPolicyNever
				lastActionOf(in, "w1", func(n *v1alpha1.NodeStatus) {
					n.Phase = preflight
					n.LastAction = &v1alpha1.NodeAction{Type: string(ActionDryRun), Attempt: 1, Acknowledged: true}
				})
				in.Nodes["w1"] = needsReboot("machine.kernel.args")
			},
		},
		{
			name:  "a node with an installed Talos upgrade",
			setup: rejectedInput,
			change: func(in *Input) {
				lastActionOf(in, "w1", func(n *v1alpha1.NodeStatus) {
					n.Upgrade = &v1alpha1.UpgradeStatus{From: "v1.14.5", To: "v1.14.7", Installed: true, Done: true}
				})
			},
			wantMessage: "node w1 had Talos v1.14.7 installed",
		},
		{
			name:  "a held node the controller cordoned",
			setup: rejectedInput,
			change: func(in *Input) {
				in.Held = map[string]string{"w2": "spec.rollout.heldNodes"}
				lastActionOf(in, "w2", func(n *v1alpha1.NodeStatus) { n.CordonedByController = true })
			},
			wantMessage: "node w2 was cordoned by the controller",
		},
		{
			name:  "a node with a reboot recorded",
			setup: rejectedInput,
			change: func(in *Input) {
				lastActionOf(in, "w1", func(n *v1alpha1.NodeStatus) { n.BootID = "boot-1" })
			},
			wantMessage: "node w1 has a reboot recorded",
		},
		{
			// A pull runs for every node of a Talos upgrade before the
			// first drain; replacing the rollout under it would leave the
			// call running for a rollout that no longer exists.
			name:        "a node with an installer pull in flight",
			setup:       downgradeInput,
			change:      func(in *Input) { in.InFlight = map[string][]ActionType{"w1": {ActionPullInstaller}} },
			wantMessage: "node w1 has PullInstaller in flight",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := tt.setup(t)
			in.Newer = newer
			if tt.change != nil {
				tt.change(&in)
			}
			d := Decide(in)
			if !tt.replace {
				require.NotNil(t, d.Status.Rollout)
				assert.Equal(t, rolloutPaused, d.Status.Rollout.Phase)
				assert.Equal(t, digestA, d.Status.Rollout.Digest)
				assert.NotContains(t, d.Actions, act(ActionUnpin, ""))
				assert.Contains(t, d.Status.Rollout.Message, tt.wantMessage)
				return
			}
			assert.Nil(t, d.Status.Rollout)
			assert.Equal(t, acts(act(ActionUnpin, "")), d.Actions)
			assert.Equal(t, requeueFast, d.RequeueAfter)
			assert.Equal(t, []string{ReasonRolloutReplaced}, reasons(d))
			assert.Equal(t, pending, node(t, d, "w1").Phase)
			assert.Nil(t, node(t, d, "w1").LastAction)
			assert.Equal(t, ReasonRolloutReplaced, cond(t, d, v1alpha1.ConditionReady).Reason)
			assert.Equal(t, "NotStalled", cond(t, d, v1alpha1.ConditionStalled).Reason)
		})
	}
}

// After the replacement the next decision, with the source's desired state,
// starts the rollout of the newer revision.
func TestReplacedRolloutRestartsFromTheNewRevision(t *testing.T) {
	in := rejectedInput(t)
	in.Newer = newer
	in.Cluster.HoldsLease = true
	d := Decide(in)
	require.Nil(t, d.Status.Rollout)
	assert.Equal(t, acts(act(ActionUnpin, ""), act(ActionReleaseLease, "")), d.Actions)

	in.Status, in.Now = d.Status, in.Now.Add(5*time.Second)
	in.Newer = Desired{}
	in.Cluster.HoldsLease = false
	in.Desired = Desired{Revision: newer.Revision, Digest: newer.Digest, Nodes: in.Desired.Nodes}
	d = Decide(in)
	require.NotNil(t, d.Status.Rollout)
	assert.Equal(t, digestB, d.Status.Rollout.Digest)
	assert.Equal(t, acts(act(ActionPin, "")), d.Actions)
	assert.Equal(t, pending, node(t, d, "w1").Phase)
}
