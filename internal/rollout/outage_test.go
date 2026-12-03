package rollout

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
)

func apiDown(down bool) func(in *Input) {
	return func(in *Input) { in.Cluster.KubernetesAPIDown = down }
}

// midDrainInput is disruptiveInput after the drain started, as the next
// decision sees it.
func midDrainInput(t *testing.T) Input {
	t.Helper()
	in := disruptiveInput()
	ds := run(t, in, startDisruptive()[:3])
	in.Status = *ds[len(ds)-1].Status.DeepCopy()
	in.Now = in.Now.Add(15 * time.Second)
	obs(&in, "w1", func(o *Observation) { o.Unschedulable = true })
	return in
}

// soleControlPlaneInput is a cluster the controller reaches from outside,
// with one control plane that needs a reboot.
func soleControlPlaneInput() Input {
	in := newInput([]DesiredNode{controlPlane("cp1")},
		map[string]Observation{"cp1": etcd(needsReboot("machine.kernel.args"))})
	in.ApprovedDigest = digestA
	in.Cluster.HoldsLease = true
	in.Cluster.Remote = true
	in.Cluster.EtcdMembers, in.Cluster.EtcdHealthyMembers = 1, 1
	return in
}

// soleControlPlaneToReboot are the steps that take that control plane to its reboot.
func soleControlPlaneToReboot() []step {
	return []step{
		{name: "start", want: want{actions: acts(act(ActionPin, "")), events: evs(ReasonRolloutStarted), requeue: requeueFast}},
		{name: "dry run", after: 5 * time.Second, want: want{actions: acts(act(ActionDryRun, "cp1")), requeue: requeueFast}},
		{
			name: "drain", after: 5 * time.Second,
			want: want{nodes: map[string]v1alpha1.NodePhase{"cp1": draining},
				actions: acts(act(ActionCordon, "cp1"), act(ActionDrainStep, "cp1")), events: evs(ReasonNodeDraining), requeue: requeueFast},
		},
		{
			name: "stage", after: 5 * time.Second,
			change: func(in *Input) { obs(in, "cp1", func(o *Observation) { o.Unschedulable, o.DrainDone = true, true }) },
			want:   want{nodes: map[string]v1alpha1.NodePhase{"cp1": staging}, actions: acts(act(ActionApplyStaged, "cp1")), requeue: requeueFast},
		},
		{
			name: "reboot", after: 5 * time.Second,
			change: func(in *Input) { in.Nodes["cp1"] = staged(in.Nodes["cp1"]) },
			want: want{nodes: map[string]v1alpha1.NodePhase{"cp1": rebooting},
				actions: acts(Action{Type: ActionReboot, Node: "cp1"}), events: evs(ReasonNodeRebooting), requeue: requeueFast},
			check: func(t *testing.T, d Decision) {
				assert.False(t, d.Actions[0].ForfeitEtcd, "the only member has no one to hand leadership to")
			},
		},
	}
}

// back is the control plane after its reboot, at its target.
func back(in *Input) {
	o := etcd(healthy())
	o.BootID, o.Unschedulable = "boot-2", true
	in.Nodes["cp1"] = o
}

func TestKubernetesAPIOutage(t *testing.T) {
	tests := []struct {
		name  string
		in    func(t *testing.T) Input
		steps []step
		after func(t *testing.T, ds []Decision)
	}{
		{
			name: "an outage during a drain holds the rollout, also once the API answers again",
			in:   midDrainInput,
			steps: []step{
				{
					name: "down", change: apiDown(true),
					want: want{rollout: progressing, nodes: map[string]v1alpha1.NodePhase{"w1": draining},
						actions: acts(act(ActionDrainStep, "w1")), requeue: requeueFast},
					check: func(t *testing.T, d Decision) {
						require.NotNil(t, d.Status.Rollout.KubernetesAPIUnavailableSince)
					},
				},
				{
					name: "still down", after: 30 * time.Second,
					want: want{rollout: rolloutPaused, nodes: map[string]v1alpha1.NodePhase{"w1": draining},
						events: evs(ReasonKubernetesAPIOutage),
						conds:  map[string]metav1.ConditionStatus{v1alpha1.ConditionStalled: condTrue}},
					check: func(t *testing.T, d Decision) {
						h := d.Status.Rollout.Hold
						require.NotNil(t, h)
						assert.Equal(t, ReasonKubernetesAPIOutage, h.Reason)
						assert.Contains(t, h.Message, "node w1 was Draining")
					},
				},
				{
					name: "answers again", after: 10 * time.Minute, change: apiDown(false),
					want: want{rollout: rolloutPaused, nodes: map[string]v1alpha1.NodePhase{"w1": draining},
						conds: map[string]metav1.ConditionStatus{v1alpha1.ConditionStalled: condTrue}},
				},
				{
					name: "resumed", after: time.Hour,
					change: func(in *Input) { in.ResumeRequested = true },
					want: want{rollout: progressing, nodes: map[string]v1alpha1.NodePhase{"w1": draining},
						actions: acts(act(ActionDrainStep, "w1")), events: evs(ReasonRolloutResumed), requeue: requeueFast},
					check: func(t *testing.T, d Decision) {
						assert.Nil(t, d.Status.Rollout.Hold)
						assert.Nil(t, d.Status.Rollout.KubernetesAPIUnavailableSince)
						assert.Equal(t, t0.Add(15*time.Second+30*time.Second+10*time.Minute+time.Hour),
							node(t, d, "w1").PhaseStartTime.Time, "the drain gets its full timeout again")
					},
				},
			},
		},
		{
			name: "an outage seen once and over at the next decision holds",
			in:   midDrainInput,
			steps: []step{
				{name: "down", change: apiDown(true),
					want: want{actions: acts(act(ActionDrainStep, "w1")), requeue: requeueFast}},
				{name: "back a minute later", after: time.Minute, change: apiDown(false),
					want: want{rollout: rolloutPaused, events: evs(ReasonKubernetesAPIOutage)}},
			},
		},
		{
			name: "a blip shorter than the grace period is forgotten",
			in:   midDrainInput,
			steps: []step{
				{name: "down", change: apiDown(true),
					want: want{actions: acts(act(ActionDrainStep, "w1")), requeue: requeueFast}},
				{name: "back", after: 10 * time.Second, change: apiDown(false),
					want: want{rollout: progressing, actions: acts(act(ActionDrainStep, "w1")), requeue: requeueFast},
					check: func(t *testing.T, d Decision) {
						assert.Nil(t, d.Status.Rollout.KubernetesAPIUnavailableSince)
						assert.Nil(t, d.Status.Rollout.Hold)
					}},
			},
		},
		{
			name: "an outage before any node is in progress is left to the gates",
			in: func(*testing.T) Input {
				in := disruptiveInput()
				in.Cluster.KubernetesAPIDown = true
				return in
			},
			steps: append(startDisruptive()[:2], step{
				name: "much later", after: time.Hour,
				want: want{rollout: progressing, nodes: map[string]v1alpha1.NodePhase{"w1": draining},
					actions: acts(act(ActionCordon, "w1"), act(ActionDrainStep, "w1")), events: evs(ReasonNodeDraining), requeue: requeueFast},
				check: func(t *testing.T, d Decision) { assert.Nil(t, d.Status.Rollout.Hold) },
			}),
		},
		{
			name: "the only control plane of a remote cluster reboots through its expected outage",
			in:   func(*testing.T) Input { return soleControlPlaneInput() },
			steps: append(soleControlPlaneToReboot(),
				step{
					name: "API down while it reboots", after: 5 * time.Minute,
					change: func(in *Input) {
						in.Cluster.KubernetesAPIDown = true
						in.Cluster.EtcdMembers, in.Cluster.EtcdHealthyMembers = 0, 0
						obs(in, "cp1", func(o *Observation) { o.TalosReachable = false })
					},
					want: want{rollout: progressing, nodes: map[string]v1alpha1.NodePhase{"cp1": rebooting}, requeue: requeueFast},
					check: func(t *testing.T, d Decision) {
						assert.Nil(t, d.Status.Rollout.KubernetesAPIUnavailableSince)
					},
				},
				step{
					name: "back, the API not yet", after: 5 * time.Minute,
					change: func(in *Input) {
						back(in)
						obs(in, "cp1", func(o *Observation) { o.KubeReady, o.APIServerReady = false, false })
					},
					want: want{nodes: map[string]v1alpha1.NodePhase{"cp1": recovering}, requeue: requeueFast},
				},
				step{
					name: "API answers", after: time.Minute,
					change: func(in *Input) {
						back(in)
						in.Cluster.KubernetesAPIDown = false
						in.Cluster.EtcdMembers, in.Cluster.EtcdHealthyMembers = 1, 1
					},
					want: want{rollout: progressing, nodes: map[string]v1alpha1.NodePhase{"cp1": verifying}, requeue: requeueSlow},
				},
				step{
					name: "verified", after: 2 * time.Minute,
					want: want{nodes: map[string]v1alpha1.NodePhase{"cp1": completed},
						actions: acts(act(ActionUncordon, "cp1")), events: evs(ReasonNodeCompleted), requeue: requeueFast},
				},
			),
			after: func(t *testing.T, ds []Decision) {
				assert.Equal(t, 1, count(ds, ActionReboot, "cp1"))
				for _, d := range ds {
					assert.Nil(t, d.Status.Rollout.Hold)
				}
			},
		},
		{
			name: "the only control plane's outage outside its reboot holds",
			in:   func(*testing.T) Input { return soleControlPlaneInput() },
			steps: append(soleControlPlaneToReboot()[:3],
				step{name: "down while draining", after: 5 * time.Second,
					change: func(in *Input) {
						in.Cluster.KubernetesAPIDown = true
						obs(in, "cp1", func(o *Observation) { o.Unschedulable = true })
					},
					want: want{actions: acts(act(ActionDrainStep, "cp1")), requeue: requeueFast}},
				step{name: "still down", after: 30 * time.Second,
					want: want{rollout: rolloutPaused, events: evs(ReasonKubernetesAPIOutage)}},
			),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ds := run(t, tt.in(t), tt.steps)
			if tt.after != nil {
				tt.after(t, ds)
			}
		})
	}
}

func adopting(in *Input) { in.Replica.Adopting = true }

func TestTakeover(t *testing.T) {
	tests := []struct {
		name  string
		in    func(t *testing.T) Input
		steps []step
	}{
		{
			name: "a disruptive step in flight is held until a resume",
			in:   midDrainInput,
			steps: []step{
				{
					name: "first decision of a new leader", change: adopting,
					want: want{rollout: rolloutPaused, nodes: map[string]v1alpha1.NodePhase{"w1": draining},
						events: evs(ReasonTakeoverUnverified),
						conds:  map[string]metav1.ConditionStatus{v1alpha1.ConditionStalled: condTrue}},
					check: func(t *testing.T, d Decision) {
						assert.True(t, d.Adopted)
						require.NotNil(t, d.Status.Rollout.Hold)
						assert.Contains(t, d.Status.Rollout.Hold.Message, "node w1 was Draining")
					},
				},
				{
					name: "held", after: time.Hour, change: func(in *Input) { in.Replica.Adopting = false },
					want: want{rollout: rolloutPaused, nodes: map[string]v1alpha1.NodePhase{"w1": draining}},
				},
				{
					name: "resumed", after: time.Minute, change: func(in *Input) { in.ResumeRequested = true },
					want: want{rollout: progressing, nodes: map[string]v1alpha1.NodePhase{"w1": draining},
						actions: acts(act(ActionDrainStep, "w1")), events: evs(ReasonRolloutResumed), requeue: requeueFast},
				},
			},
		},
		{
			name: "a resume settles a takeover of a rollout held before the restart",
			in:   midDrainInput,
			steps: []step{
				{name: "held by the previous leader", change: apiDown(true),
					want: want{actions: acts(act(ActionDrainStep, "w1")), requeue: requeueFast}},
				{name: "outage held", after: time.Minute,
					want: want{rollout: rolloutPaused, events: evs(ReasonKubernetesAPIOutage)}},
				{
					name: "a new leader is resumed", after: time.Hour,
					change: func(in *Input) {
						in.Cluster.KubernetesAPIDown = false
						in.Replica.Adopting = true
						in.ResumeRequested = true
					},
					want:  want{rollout: progressing, actions: acts(act(ActionDrainStep, "w1")), events: evs(ReasonRolloutResumed), requeue: requeueFast},
					check: func(t *testing.T, d Decision) { assert.True(t, d.Adopted) },
				},
			},
		},
		{
			name: "no step in flight is adopted at once",
			in:   func(*testing.T) Input { return disruptiveInput() },
			steps: append(startDisruptive()[:2], step{
				name: "new leader before the drain", after: 5 * time.Second, change: adopting,
				want: want{rollout: progressing, nodes: map[string]v1alpha1.NodePhase{"w1": draining},
					actions: acts(act(ActionCordon, "w1"), act(ActionDrainStep, "w1")), events: evs(ReasonNodeDraining), requeue: requeueFast},
				check: func(t *testing.T, d Decision) { assert.True(t, d.Adopted) },
			}),
		},
		{
			name: "a takeover while DiffOnly is not settled",
			in:   midDrainInput,
			steps: []step{{
				name: "diff only", change: func(in *Input) {
					in.Replica.Adopting = true
					in.Mode = v1alpha1.ModeDiffOnly
				},
				want:  want{rollout: rolloutPaused, events: evs(ReasonDiffOnly)},
				check: func(t *testing.T, d Decision) { assert.False(t, d.Adopted) },
			}},
		},
		{
			name: "the only control plane mid-reboot is waited for and verified at its target",
			in: func(t *testing.T) Input {
				in := soleControlPlaneInput()
				ds := run(t, in, soleControlPlaneToReboot())
				in.Status = *ds[len(ds)-1].Status.DeepCopy()
				in.Now = in.Now.Add(25 * time.Second)
				in.Cluster.KubernetesAPIDown = true
				obs(&in, "cp1", func(o *Observation) { o.TalosReachable = false })
				return in
			},
			steps: []step{
				{
					name: "not back yet", after: time.Minute, change: adopting,
					want: want{rollout: progressing, nodes: map[string]v1alpha1.NodePhase{"cp1": rebooting}, requeue: requeueFast},
					check: func(t *testing.T, d Decision) {
						assert.False(t, d.Adopted)
						assert.Nil(t, d.Status.Rollout.Hold)
						assert.Contains(t, d.Status.Rollout.Message, "waiting for it to come back at its target")
					},
				},
				{
					name: "back at its target", after: 5 * time.Minute,
					change: func(in *Input) { back(in); in.Cluster.KubernetesAPIDown = false },
					want: want{rollout: progressing, nodes: map[string]v1alpha1.NodePhase{"cp1": verifying},
						events: evs(ReasonTakeoverVerified), requeue: requeueSlow},
					check: func(t *testing.T, d Decision) { assert.True(t, d.Adopted) },
				},
			},
		},
		{
			name: "the only control plane back with another configuration is held",
			in: func(t *testing.T) Input {
				in := soleControlPlaneInput()
				ds := run(t, in, soleControlPlaneToReboot())
				in.Status = *ds[len(ds)-1].Status.DeepCopy()
				in.Now = in.Now.Add(25 * time.Second)
				return in
			},
			steps: []step{{
				name: "back, not at the target", after: 5 * time.Minute,
				change: func(in *Input) {
					adopting(in)
					o := etcd(needsReboot("machine.kernel.args"))
					o.BootID = "boot-2"
					in.Nodes["cp1"] = o
				},
				want: want{rollout: rolloutPaused, events: evs(ReasonTakeoverUnverified)},
			}},
		},
		{
			name: "the only control plane not back within its timeout is held",
			in: func(t *testing.T) Input {
				in := soleControlPlaneInput()
				ds := run(t, in, soleControlPlaneToReboot())
				in.Status = *ds[len(ds)-1].Status.DeepCopy()
				obs(&in, "cp1", func(o *Observation) { o.TalosReachable = false })
				return in
			},
			steps: []step{{
				name: "late", after: time.Hour, change: adopting,
				want: want{rollout: rolloutPaused, nodes: map[string]v1alpha1.NodePhase{"cp1": rebooting}, events: evs(ReasonTakeoverUnverified)},
			}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) { run(t, tt.in(t), tt.steps) })
	}
}

// On the cluster the controller runs in, the only control plane is never
// rebooted, whatever the other gates say.
func TestSoleControlPlaneOfOwnClusterStillPauses(t *testing.T) {
	in := soleControlPlaneInput()
	in.Cluster.Remote = false
	ds := run(t, in, soleControlPlaneToReboot()[:2])
	in.Status = ds[len(ds)-1].Status
	ackDryRuns(&in.Status)
	in.Now = in.Now.Add(time.Minute)
	d := Decide(in)
	assert.Equal(t, v1alpha1.NodePaused, node(t, d, "cp1").Phase)
	assert.Empty(t, d.Actions)
}
