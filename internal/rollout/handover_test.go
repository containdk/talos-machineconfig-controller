package rollout

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
)

const leaderLease = 15 * time.Second

// ownNodeInput is a rollout that reboots w1, the node the leading replica "a"
// runs on, with replica "b" running elsewhere.
func ownNodeInput() Input {
	in := disruptiveInput()
	in.Cluster.ControllerNode = "w1"
	in.Replica = Replica{Identity: "a", LeadingSince: t0.Add(-time.Hour), LeaseDuration: leaderLease, Standbys: []string{"b"}}
	return in
}

// handedOver are the steps up to the leader recording the handover.
func handedOver() []step {
	return append(startDisruptive()[:2], step{
		name: "hand over", after: 5 * time.Second,
		want: want{rollout: progressing, nodes: map[string]v1alpha1.NodePhase{"w1": preflight},
			actions: acts(act(ActionHandOver, "")), events: evs(ReasonHandingOver), requeue: requeueSlow},
		check: func(t *testing.T, d Decision) {
			h := d.Status.Rollout.Handover
			require.NotNil(t, h)
			assert.Equal(t, digestA, h.Digest)
			assert.Equal(t, "w1", h.Node)
			assert.Equal(t, "a", h.Leader)
			assert.Equal(t, []string{"b"}, h.Successors)
			assert.Equal(t, t0.Add(10*time.Second), h.RecordedAt.Time)
			assert.Equal(t, t0.Add(10*time.Second+3*leaderLease), h.Deadline.Time)
			assert.Empty(t, h.AcceptedBy)
		},
	})
}

// successor makes replica id, on node w2, the leader since leading.
func successor(id string, leading time.Time) func(in *Input) {
	return func(in *Input) {
		in.Cluster.ControllerNode = "w2"
		in.Replica = Replica{Identity: id, LeadingSince: leading, LeaseDuration: leaderLease, Standbys: []string{"c"}, Adopting: true}
	}
}

func TestHandover(t *testing.T) {
	recorded := t0.Add(10 * time.Second)
	tests := []struct {
		name  string
		in    func() Input
		steps []step
		after func(t *testing.T, ds []Decision)
	}{
		{
			name: "the successor upgrades the leader's node once",
			in:   ownNodeInput,
			steps: append(handedOver(),
				step{
					name: "the leader still leads", after: 2 * time.Second,
					want: want{rollout: progressing, nodes: map[string]v1alpha1.NodePhase{"w1": preflight},
						actions: acts(act(ActionHandOver, "")), requeue: requeueFast},
				},
				step{
					name: "the successor takes over", after: 3 * time.Second,
					change: successor("b", recorded.Add(4*time.Second)),
					want: want{rollout: progressing, nodes: map[string]v1alpha1.NodePhase{"w1": draining},
						actions: acts(act(ActionCordon, "w1"), act(ActionDrainStep, "w1")),
						events:  evs(ReasonHandoverAccepted, ReasonNodeDraining), requeue: requeueFast},
					check: func(t *testing.T, d Decision) {
						require.NotNil(t, d.Status.Rollout.Handover)
						assert.Equal(t, "b", d.Status.Rollout.Handover.AcceptedBy)
					},
				},
				step{
					name: "stage", after: 5 * time.Second,
					change: func(in *Input) { obs(in, "w1", func(o *Observation) { o.Unschedulable, o.DrainDone = true, true }) },
					want:   want{nodes: map[string]v1alpha1.NodePhase{"w1": staging}, actions: acts(act(ActionApplyStaged, "w1")), requeue: requeueFast},
				},
				step{
					name: "reboot", after: 5 * time.Second,
					change: func(in *Input) { in.Nodes["w1"] = staged(in.Nodes["w1"]) },
					want:   want{nodes: map[string]v1alpha1.NodePhase{"w1": rebooting}, actions: acts(act(ActionReboot, "w1")), events: evs(ReasonNodeRebooting), requeue: requeueFast},
				},
				step{
					name: "back", after: 2 * time.Minute,
					change: func(in *Input) {
						o := healthy()
						o.BootID, o.Unschedulable = "boot-2", true
						in.Nodes["w1"] = o
					},
					want: want{nodes: map[string]v1alpha1.NodePhase{"w1": verifying}, requeue: requeueSlow},
				},
				step{
					name: "complete", after: time.Minute,
					want: want{nodes: map[string]v1alpha1.NodePhase{"w1": completed},
						actions: acts(act(ActionUncordon, "w1")), events: evs(ReasonNodeCompleted), requeue: requeueFast},
					check: func(t *testing.T, d Decision) { assert.Nil(t, d.Status.Rollout.Handover) },
				},
			),
			after: func(t *testing.T, ds []Decision) {
				assert.Equal(t, 1, count(ds, ActionReboot, "w1"))
				assert.Equal(t, 1, count(ds, ActionDryRun, "w1"))
			},
		},
		{
			name: "a replica started after the record holds the rollout until a resume",
			in:   ownNodeInput,
			steps: append(handedOver(),
				step{
					name: "a new process leads", after: 5 * time.Second,
					change: successor("a2", recorded.Add(4*time.Second)),
					want: want{rollout: rolloutPaused, nodes: map[string]v1alpha1.NodePhase{"w1": preflight},
						events: evs(ReasonHandoverUnverified),
						conds:  map[string]metav1.ConditionStatus{v1alpha1.ConditionStalled: condTrue}},
					check: func(t *testing.T, d Decision) {
						h := d.Status.Rollout.Hold
						require.NotNil(t, h)
						assert.Equal(t, ReasonHandoverUnverified, h.Reason)
						assert.Contains(t, h.Message, "was not running when the handover was recorded")
						assert.Equal(t, ReasonHandoverUnverified, cond(t, d, v1alpha1.ConditionStalled).Reason)
					},
				},
				step{
					name: "held, nothing moves", after: time.Hour,
					want: want{rollout: rolloutPaused, nodes: map[string]v1alpha1.NodePhase{"w1": preflight},
						conds: map[string]metav1.ConditionStatus{v1alpha1.ConditionStalled: condTrue}},
				},
				step{
					name: "resumed", after: time.Minute,
					change: func(in *Input) { in.ResumeRequested = true },
					want: want{rollout: progressing, nodes: map[string]v1alpha1.NodePhase{"w1": draining},
						actions: acts(act(ActionCordon, "w1"), act(ActionDrainStep, "w1")),
						events:  evs(ReasonRolloutResumed, ReasonNodeDraining), requeue: requeueFast,
						conds: map[string]metav1.ConditionStatus{v1alpha1.ConditionStalled: condFalse}},
					check: func(t *testing.T, d Decision) {
						assert.Nil(t, d.Status.Rollout.Hold)
						assert.Nil(t, d.Status.Rollout.Handover)
					},
				},
			),
		},
		{
			name: "a successor that took leadership after the deadline holds",
			in:   ownNodeInput,
			steps: append(handedOver(),
				step{
					name: "late", after: time.Minute,
					change: successor("b", recorded.Add(3*leaderLease)),
					want: want{rollout: rolloutPaused, nodes: map[string]v1alpha1.NodePhase{"w1": preflight},
						events: evs(ReasonHandoverUnverified)},
					check: func(t *testing.T, d Decision) {
						assert.Contains(t, d.Status.Rollout.Hold.Message, "after the handover deadline")
					},
				},
			),
		},
		{
			name: "no other replica pauses before the drain and continues once one runs",
			in: func() Input {
				in := ownNodeInput()
				in.Replica.Standbys = nil
				return in
			},
			steps: append(startDisruptive()[:2],
				step{
					name: "no standby", after: 5 * time.Second,
					want: want{rollout: rolloutPaused, nodes: map[string]v1alpha1.NodePhase{"w1": paused},
						events: evs(ReasonControllerNode)},
					check: func(t *testing.T, d Decision) {
						assert.Contains(t, node(t, d, "w1").Message, "no other replica of the controller runs on another node")
						assert.Nil(t, d.Status.Rollout.Hold, "the pause is a gate, not a hold")
					},
				},
				step{
					name: "a standby starts", after: time.Minute,
					change: func(in *Input) { in.Replica.Standbys = []string{"b"} },
					want: want{rollout: progressing, nodes: map[string]v1alpha1.NodePhase{"w1": preflight},
						actions: acts(act(ActionHandOver, "")), events: evs(ReasonHandingOver), requeue: requeueSlow},
				},
			),
		},
		{
			name: "the handover waits for another set's disruptive step",
			in: func() Input {
				in := ownNodeInput()
				in.Replica.Busy = []string{"ns/other"}
				return in
			},
			steps: append(startDisruptive()[:2],
				step{
					name: "busy", after: 5 * time.Second,
					want: want{rollout: progressing, nodes: map[string]v1alpha1.NodePhase{"w1": preflight}, requeue: requeueSlow},
					check: func(t *testing.T, d Decision) {
						assert.Contains(t, node(t, d, "w1").Message, "ns/other")
						assert.Nil(t, d.Status.Rollout.Handover)
					},
				},
				step{
					name: "free", after: time.Minute,
					change: func(in *Input) { in.Replica.Busy = nil },
					want: want{nodes: map[string]v1alpha1.NodePhase{"w1": preflight},
						actions: acts(act(ActionHandOver, "")), events: evs(ReasonHandingOver), requeue: requeueSlow},
				},
			),
		},
		{
			name: "the handover waits for a Talos call in flight",
			in: func() Input {
				in := ownNodeInput()
				in.InFlight = map[string][]ActionType{"w1": {ActionPullInstaller}}
				return in
			},
			steps: append(startDisruptive()[:2],
				step{
					name: "in flight", after: 5 * time.Second,
					want: want{rollout: progressing, nodes: map[string]v1alpha1.NodePhase{"w1": preflight}, requeue: requeueSlow},
					check: func(t *testing.T, d Decision) {
						assert.Contains(t, node(t, d, "w1").Message, "the Talos calls in flight for w1 return")
						assert.Nil(t, d.Status.Rollout.Handover)
					},
				},
				step{
					name: "returned", after: time.Minute,
					change: func(in *Input) { in.InFlight = nil },
					want: want{nodes: map[string]v1alpha1.NodePhase{"w1": preflight},
						actions: acts(act(ActionHandOver, "")), events: evs(ReasonHandingOver), requeue: requeueSlow},
				},
			),
		},
		{
			name: "the single control plane of the controller's cluster is never handed over",
			in: func() Input {
				in := newInput([]DesiredNode{controlPlane("cp1")},
					map[string]Observation{"cp1": etcd(needsReboot("machine.network.interfaces"))})
				in.ApprovedDigest = digestA
				in.Cluster.HoldsLease = true
				in.Cluster.EtcdMembers, in.Cluster.EtcdHealthyMembers = 1, 1
				in.Cluster.ControllerNode = "cp1"
				in.Replica = Replica{Identity: "a", LeadingSince: t0, LeaseDuration: leaderLease, Standbys: []string{"b"}}
				return in
			},
			steps: []step{
				{name: "start", want: want{actions: acts(act(ActionPin, "")), events: evs(ReasonRolloutStarted), requeue: requeueFast}},
				{name: "dry run", after: 5 * time.Second, want: want{actions: acts(act(ActionDryRun, "cp1")), requeue: requeueFast}},
				{
					name: "pause", after: 5 * time.Second,
					want: want{rollout: rolloutPaused, nodes: map[string]v1alpha1.NodePhase{"cp1": paused},
						events: evs(ReasonSingleControlPlane)},
				},
				{
					name: "stays paused", after: time.Hour,
					want: want{rollout: rolloutPaused, nodes: map[string]v1alpha1.NodePhase{"cp1": paused}},
				},
			},
			after: func(t *testing.T, ds []Decision) {
				assert.Equal(t, 0, count(ds, ActionHandOver, ""))
				assert.Equal(t, 0, count(ds, ActionCordon, "cp1"))
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ds := run(t, tt.in(), tt.steps)
			if tt.after != nil {
				tt.after(t, ds)
			}
		})
	}
}

// A drain that has started on the node the controller now runs on is not
// handed over: the replica on a node being drained pauses.
func TestHandoverOnlyFromPreflight(t *testing.T) {
	in := disruptiveInput()
	in.Replica = Replica{Identity: "a", LeadingSince: t0, LeaseDuration: leaderLease, Standbys: []string{"b"}}
	ds := run(t, in, startDisruptive()[:3])
	in.Status = ds[len(ds)-1].Status
	in.Now = in.Now.Add(time.Minute)
	in.Cluster.ControllerNode = "w1"
	obs(&in, "w1", func(o *Observation) { o.Unschedulable = true })
	d := Decide(in)
	assert.Equal(t, v1alpha1.NodePaused, node(t, d, "w1").Phase)
	assert.Contains(t, node(t, d, "w1").Message, "move it and resume")
	assert.Empty(t, d.Actions)
}

func TestDisruptive(t *testing.T) {
	for _, p := range []v1alpha1.NodePhase{draining, staging, v1alpha1.NodeUpgrading, rebooting, recovering} {
		assert.True(t, Disruptive(p), p)
	}
	for _, p := range []v1alpha1.NodePhase{pending, preflight, applying, committing, verifying, completed, paused, failed, inSync} {
		assert.False(t, Disruptive(p), p)
	}
}
