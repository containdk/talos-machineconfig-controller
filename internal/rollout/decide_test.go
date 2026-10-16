package rollout

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/neticdk/go-stdlib/assert"
	"github.com/neticdk/go-stdlib/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
)

var t0 = time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)

var (
	digestA = "sha256:" + strings.Repeat("a", 64)
	digestB = "sha256:" + strings.Repeat("b", 64)
)

const (
	pending      = v1alpha1.NodePending
	preflight    = v1alpha1.NodePreflight
	awaitingAppr = v1alpha1.NodeAwaitingApproval
	applying     = v1alpha1.NodeApplying
	draining     = v1alpha1.NodeDraining
	rebooting    = v1alpha1.NodeRebooting
	recovering   = v1alpha1.NodeRecovering
	verifying    = v1alpha1.NodeVerifying
	completed    = v1alpha1.NodeCompleted
	paused       = v1alpha1.NodePaused
	failed       = v1alpha1.NodeFailed
	inSync       = v1alpha1.NodeInSync
	awaitingNode = v1alpha1.NodeAwaitingNode

	progressing     = v1alpha1.RolloutProgressing
	rolloutApproval = v1alpha1.RolloutAwaitingApproval
	rolloutPaused   = v1alpha1.RolloutPaused
	rolloutDone     = v1alpha1.RolloutCompleted

	condTrue    = metav1.ConditionTrue
	condFalse   = metav1.ConditionFalse
	condUnknown = metav1.ConditionUnknown
)

func worker(name string) DesiredNode {
	return DesiredNode{Name: name, Address: name + ".example", Role: "worker", Digest: "digest-" + name}
}

func controlPlane(name string) DesiredNode {
	return DesiredNode{Name: name, Address: name + ".example", Role: roleControlPlane, Digest: "digest-" + name}
}

func healthy() Observation {
	return Observation{TalosReachable: true, InSync: true, BootID: "boot-1", TalosHealthy: true, KubeReady: true}
}

func live() Observation {
	o := healthy()
	o.InSync = false
	return o
}

func needsReboot(paths ...string) Observation {
	o := live()
	o.NeedsReboot = true
	o.RebootPaths = paths
	return o
}

func etcd(o Observation) Observation {
	o.EtcdMember, o.EtcdHealthy = true, true
	return o
}

func newInput(nodes []DesiredNode, obs map[string]Observation) Input {
	return Input{
		Now:     t0,
		Policy:  v1alpha1.RolloutPolicy{RebootPolicy: v1alpha1.RebootPolicyManual},
		Budget:  1,
		Desired: Desired{Revision: "rev-1", Digest: digestA, Nodes: nodes},
		Nodes:   obs,
		Cluster: ClusterObservation{EtcdMembers: 3, EtcdHealthyMembers: 3, ChecksPassing: true},
	}
}

func act(t ActionType, node string) Action { return Action{Type: t, Node: node} }

func acts(a ...Action) []Action {
	if len(a) == 0 {
		return nil
	}
	return a
}

func evs(r ...string) []string {
	if len(r) == 0 {
		return nil
	}
	return r
}

// obs edits the observation of one node in place.
func obs(in *Input, node string, f func(o *Observation)) {
	o := in.Nodes[node]
	f(&o)
	in.Nodes[node] = o
}

type want struct {
	rollout v1alpha1.RolloutPhase // checked when set
	nodes   map[string]v1alpha1.NodePhase
	actions []Action // always checked; nil means none
	events  []string // reasons, always checked; nil means none
	requeue time.Duration
	conds   map[string]metav1.ConditionStatus
}

type step struct {
	name   string
	after  time.Duration // time passed since the previous step
	change func(in *Input)
	want   want
	check  func(t *testing.T, d Decision)
}

// run drives Decide across steps, feeding each returned status into the next
// step as the controller would after persisting it. Every step also checks
// that Decide is deterministic and leaves its input alone.
func run(t *testing.T, in Input, steps []step) []Decision {
	t.Helper()
	var out []Decision
	for i, s := range steps {
		in.Now = in.Now.Add(s.after)
		if s.change != nil {
			s.change(&in)
		}
		before := in.Status.DeepCopy()
		d := Decide(in)
		require.Equal(t, in.Status, *before, "step %d %s: Decide changed its input", i, s.name)
		require.Equal(t, Decide(in), d, "step %d %s: Decide is not deterministic", i, s.name)
		s.want.verify(t, fmt.Sprintf("step %d %s", i, s.name), d)
		if s.check != nil {
			s.check(t, d)
		}
		out = append(out, d)
		in.Status = d.Status
		in.ResumeRequested = false
	}
	return out
}

func (w want) verify(t *testing.T, label string, d Decision) {
	t.Helper()
	assert.Equal(t, d.Actions, w.actions, label+": actions")
	var reasons []string
	for _, e := range d.Events {
		reasons = append(reasons, e.Reason)
	}
	assert.Equal(t, reasons, w.events, label+": events")
	assert.Equal(t, d.RequeueAfter, w.requeue, label+": requeue")
	if w.rollout != "" {
		require.NotNil(t, d.Status.Rollout, label+": rollout")
		assert.Equal(t, d.Status.Rollout.Phase, w.rollout, label+": rollout phase")
	}
	for name, phase := range w.nodes {
		assert.Equal(t, node(t, d, name).Phase, phase, label+": phase of "+name)
	}
	for typ, status := range w.conds {
		c := meta.FindStatusCondition(d.Status.Conditions, typ)
		require.NotNil(t, c, label+": condition "+typ)
		assert.Equal(t, c.Status, status, label+": condition "+typ)
	}
}

func node(t *testing.T, d Decision, name string) v1alpha1.NodeStatus {
	t.Helper()
	for _, n := range d.Status.Nodes {
		if n.Name == name {
			return n
		}
	}
	t.Fatalf("node %s not in status", name)
	return v1alpha1.NodeStatus{}
}

func cond(t *testing.T, d Decision, typ string) metav1.Condition {
	t.Helper()
	c := meta.FindStatusCondition(d.Status.Conditions, typ)
	require.NotNil(t, c, "condition "+typ)
	return *c
}

func count(ds []Decision, typ ActionType, nodeName string) int {
	n := 0
	for _, d := range ds {
		for _, a := range d.Actions {
			if a.Type == typ && a.Node == nodeName {
				n++
			}
		}
	}
	return n
}

// startSteps are the two steps every rollout of w1 begins with when the node
// needs a reboot that is approved and the lease is held.
func startDisruptive() []step {
	return []step{
		{
			name: "start",
			want: want{rollout: progressing, nodes: map[string]v1alpha1.NodePhase{"w1": pending},
				actions: acts(act(ActionPin, "")), events: evs(ReasonRolloutStarted), requeue: requeueFast},
		},
		{
			name: "cordon and drain", after: 5 * time.Second,
			want: want{nodes: map[string]v1alpha1.NodePhase{"w1": draining},
				actions: acts(act(ActionCordon, "w1"), act(ActionDrainStep, "w1")),
				events:  evs(ReasonNodeDraining), requeue: requeueFast},
			check: func(t *testing.T, d Decision) {
				assert.True(t, node(t, d, "w1").CordonedByController)
			},
		},
		{
			name: "drained, stage and reboot", after: 5 * time.Second,
			change: func(in *Input) {
				obs(in, "w1", func(o *Observation) { o.Unschedulable, o.DrainDone = true, true })
			},
			want: want{nodes: map[string]v1alpha1.NodePhase{"w1": rebooting},
				actions: acts(act(ActionApplyStaged, "w1"), act(ActionReboot, "w1")),
				events:  evs(ReasonNodeRebooting), requeue: requeueFast},
		},
	}
}

func disruptiveInput() Input {
	in := newInput([]DesiredNode{worker("w1")}, map[string]Observation{"w1": needsReboot("machine.kernel.args")})
	in.ApprovedDigest = digestA
	in.Cluster.HoldsLease = true
	return in
}

func TestDecide(t *testing.T) {
	tests := []struct {
		name  string
		in    func() Input
		steps []step
		after func(t *testing.T, ds []Decision)
	}{
		{
			name: "all in sync",
			in: func() Input {
				return newInput([]DesiredNode{worker("w1"), controlPlane("cp1")},
					map[string]Observation{"w1": healthy(), "cp1": etcd(healthy())})
			},
			steps: []step{
				{
					name: "idle",
					want: want{nodes: map[string]v1alpha1.NodePhase{"w1": inSync, "cp1": inSync},
						conds: map[string]metav1.ConditionStatus{
							v1alpha1.ConditionReady: condTrue, v1alpha1.ConditionReconciling: condFalse,
							v1alpha1.ConditionStalled: condFalse, v1alpha1.ConditionHealthy: condUnknown,
							v1alpha1.ConditionRebootRequired: condFalse, v1alpha1.ConditionApprovalRequired: condFalse,
						}},
					check: func(t *testing.T, d Decision) {
						assert.Nil(t, d.Status.Rollout)
						assert.Equal(t, d.Status.LastAppliedDigest, digestA)
						assert.Equal(t, node(t, d, "w1").AppliedDigest, "digest-w1")
						for _, c := range d.Status.Conditions {
							assert.True(t, c.LastTransitionTime.Equal(&metav1.Time{Time: t0}), c.Type)
						}
					},
				},
				{
					name: "leftover lease released", after: time.Minute,
					change: func(in *Input) { in.Cluster.HoldsLease = true },
					want:   want{actions: acts(act(ActionReleaseLease, ""))},
				},
				{
					name: "known node unreachable", after: time.Minute,
					change: func(in *Input) {
						in.Cluster.HoldsLease = false
						in.Nodes["w1"] = Observation{}
					},
					want: want{nodes: map[string]v1alpha1.NodePhase{"w1": inSync},
						conds: map[string]metav1.ConditionStatus{v1alpha1.ConditionReady: condUnknown}},
				},
			},
		},
		{
			name: "live change on a worker end to end",
			in: func() Input {
				return newInput([]DesiredNode{worker("w1"), controlPlane("cp1")},
					map[string]Observation{"w1": live(), "cp1": etcd(healthy())})
			},
			steps: []step{
				{
					name: "start",
					want: want{rollout: progressing, nodes: map[string]v1alpha1.NodePhase{"w1": pending, "cp1": inSync},
						actions: acts(act(ActionPin, "")), events: evs(ReasonRolloutStarted), requeue: requeueFast,
						conds: map[string]metav1.ConditionStatus{
							v1alpha1.ConditionReady: condFalse, v1alpha1.ConditionReconciling: condTrue,
						}},
					check: func(t *testing.T, d Decision) {
						r := d.Status.Rollout
						assert.Equal(t, r.Digest, digestA)
						assert.Equal(t, r.Revision, "rev-1")
						assert.False(t, r.RequiresReboot)
						assert.True(t, r.StartedAt.Equal(&metav1.Time{Time: t0}))
					},
				},
				{
					name: "apply", after: 5 * time.Second,
					want: want{nodes: map[string]v1alpha1.NodePhase{"w1": applying},
						actions: acts(act(ActionApplyNoReboot, "w1")), requeue: requeueFast},
					check: func(t *testing.T, d Decision) {
						assert.Equal(t, d.Status.Rollout.CurrentNode, "w1")
					},
				},
				{
					name: "restart applies nothing again", after: 5 * time.Second,
					want: want{nodes: map[string]v1alpha1.NodePhase{"w1": applying}, requeue: requeueFast},
				},
				{
					name: "active, verify", after: 5 * time.Second,
					change: func(in *Input) { in.Nodes["w1"] = healthy() },
					want: want{nodes: map[string]v1alpha1.NodePhase{"w1": verifying}, requeue: requeueSlow,
						conds: map[string]metav1.ConditionStatus{v1alpha1.ConditionHealthy: condTrue}},
				},
				{
					name: "still stabilising", after: 20 * time.Second,
					want: want{nodes: map[string]v1alpha1.NodePhase{"w1": verifying}, requeue: requeueSlow},
				},
				{
					name: "complete", after: 10 * time.Second,
					want: want{rollout: rolloutDone, nodes: map[string]v1alpha1.NodePhase{"w1": inSync, "cp1": inSync},
						actions: acts(act(ActionUnpin, "")), events: evs(ReasonNodeCompleted, ReasonRolloutCompleted),
						conds: map[string]metav1.ConditionStatus{
							v1alpha1.ConditionReady: condTrue, v1alpha1.ConditionReconciling: condFalse,
						}},
					check: func(t *testing.T, d Decision) {
						assert.Equal(t, d.Status.LastAppliedDigest, digestA)
						assert.Equal(t, d.Status.LastAppliedRevision, "rev-1")
						assert.NotNil(t, d.Status.Rollout.CompletedAt)
						assert.Equal(t, node(t, d, "w1").AppliedDigest, "digest-w1")
					},
				},
				{
					name: "idle afterwards", after: time.Minute,
					want: want{rollout: rolloutDone, nodes: map[string]v1alpha1.NodePhase{"w1": inSync}},
				},
			},
		},
		{
			name: "health timeout fails the node and a resume applies again",
			in: func() Input {
				return newInput([]DesiredNode{worker("w1")}, map[string]Observation{"w1": live()})
			},
			steps: []step{
				{name: "start", want: want{actions: acts(act(ActionPin, "")), events: evs(ReasonRolloutStarted), requeue: requeueFast}},
				{name: "apply", after: 5 * time.Second,
					want: want{actions: acts(act(ActionApplyNoReboot, "w1")), requeue: requeueFast}},
				{
					name: "timeout", after: 10 * time.Minute,
					want: want{rollout: rolloutPaused, nodes: map[string]v1alpha1.NodePhase{"w1": failed},
						events: evs(ReasonNodeFailed),
						conds: map[string]metav1.ConditionStatus{
							v1alpha1.ConditionStalled: condTrue, v1alpha1.ConditionReady: condFalse,
							v1alpha1.ConditionReconciling: condFalse,
						}},
					check: func(t *testing.T, d Decision) {
						assert.True(t, d.Events[0].Warning)
						assert.Equal(t, cond(t, d, v1alpha1.ConditionStalled).Reason, ReasonNodeFailed)
					},
				},
				{name: "stays failed", after: time.Minute,
					want: want{rollout: rolloutPaused, nodes: map[string]v1alpha1.NodePhase{"w1": failed}}},
				{
					name: "resume", after: time.Minute,
					change: func(in *Input) { in.ResumeRequested = true },
					want: want{rollout: progressing, nodes: map[string]v1alpha1.NodePhase{"w1": applying},
						actions: acts(act(ActionApplyNoReboot, "w1")), events: evs(ReasonRolloutResumed),
						requeue: requeueFast,
						conds:   map[string]metav1.ConditionStatus{v1alpha1.ConditionStalled: condFalse}},
				},
			},
		},
		{
			name: "a timed-out apply is re-observed before it fails",
			in: func() Input {
				return newInput([]DesiredNode{worker("w1")}, map[string]Observation{"w1": live()})
			},
			steps: []step{
				{name: "start", want: want{actions: acts(act(ActionPin, "")), events: evs(ReasonRolloutStarted), requeue: requeueFast}},
				{name: "apply", want: want{actions: acts(act(ActionApplyNoReboot, "w1")), requeue: requeueFast}},
				{name: "late but active", after: time.Hour,
					change: func(in *Input) { in.Nodes["w1"] = healthy() },
					want:   want{nodes: map[string]v1alpha1.NodePhase{"w1": verifying}, requeue: requeueSlow}},
			},
		},
		{
			name: "health flaps reset stabilisation, then time out",
			in: func() Input {
				return newInput([]DesiredNode{worker("w1")}, map[string]Observation{"w1": live()})
			},
			steps: []step{
				{name: "start", want: want{actions: acts(act(ActionPin, "")), events: evs(ReasonRolloutStarted), requeue: requeueFast}},
				{name: "apply", want: want{actions: acts(act(ActionApplyNoReboot, "w1")), requeue: requeueFast}},
				{name: "active", after: 5 * time.Second,
					change: func(in *Input) { in.Nodes["w1"] = healthy() },
					want:   want{nodes: map[string]v1alpha1.NodePhase{"w1": verifying}, requeue: requeueSlow}},
				{
					name: "not ready", after: 20 * time.Second,
					change: func(in *Input) { obs(in, "w1", func(o *Observation) { o.KubeReady = false }) },
					want: want{nodes: map[string]v1alpha1.NodePhase{"w1": verifying}, requeue: requeueSlow,
						conds: map[string]metav1.ConditionStatus{v1alpha1.ConditionHealthy: condFalse}},
					check: func(t *testing.T, d Decision) {
						assert.Nil(t, node(t, d, "w1").HealthySince)
						assert.Contains(t, cond(t, d, v1alpha1.ConditionHealthy).Message, "not Ready")
					},
				},
				{name: "ready again", after: 20 * time.Second,
					change: func(in *Input) { obs(in, "w1", func(o *Observation) { o.KubeReady = true }) },
					want:   want{nodes: map[string]v1alpha1.NodePhase{"w1": verifying}, requeue: requeueSlow}},
				{name: "stabilisation restarted", after: 20 * time.Second,
					want: want{nodes: map[string]v1alpha1.NodePhase{"w1": verifying}, requeue: requeueSlow}},
				{name: "not ready past the timeout", after: 10 * time.Minute,
					change: func(in *Input) { obs(in, "w1", func(o *Observation) { o.KubeReady = false }) },
					want: want{rollout: rolloutPaused, nodes: map[string]v1alpha1.NodePhase{"w1": failed},
						events: evs(ReasonNodeFailed)},
					check: func(t *testing.T, d Decision) {
						assert.Contains(t, node(t, d, "w1").Message, "not healthy within 10m0s: Kubernetes node not Ready")
					}},
			},
		},
		{
			name: "a node installed mid-rollout waits behind the node in progress",
			in: func() Input {
				return newInput([]DesiredNode{worker("a"), worker("b")}, map[string]Observation{"b": live()})
			},
			steps: []step{
				{name: "start", want: want{nodes: map[string]v1alpha1.NodePhase{"a": awaitingNode, "b": pending},
					actions: acts(act(ActionPin, "")), events: evs(ReasonRolloutStarted), requeue: requeueFast}},
				{name: "b applies", want: want{actions: acts(act(ActionApplyNoReboot, "b")), requeue: requeueFast}},
				{name: "a installed", after: 5 * time.Second,
					change: func(in *Input) { in.Nodes["a"] = live() },
					want: want{nodes: map[string]v1alpha1.NodePhase{"a": pending, "b": applying},
						requeue: requeueFast}},
				{name: "b active", after: 5 * time.Second,
					change: func(in *Input) { in.Nodes["b"] = healthy() },
					want:   want{nodes: map[string]v1alpha1.NodePhase{"a": pending, "b": verifying}, requeue: requeueSlow}},
				{name: "b done, a starts", after: 30 * time.Second,
					want: want{nodes: map[string]v1alpha1.NodePhase{"a": applying, "b": completed},
						actions: acts(act(ActionApplyNoReboot, "a")), events: evs(ReasonNodeCompleted),
						requeue: requeueFast}},
			},
		},
		{
			name: "budget blocks until a node returns",
			in: func() Input {
				in := newInput([]DesiredNode{worker("w1"), worker("w2")},
					map[string]Observation{"w1": live(), "w2": live()})
				in.Cluster.Unavailable = []string{"w9", "w1"}
				return in
			},
			steps: []step{
				{name: "start", want: want{actions: acts(act(ActionPin, "")), events: evs(ReasonRolloutStarted), requeue: requeueFast}},
				{
					name: "wait for budget", after: 5 * time.Second,
					want: want{nodes: map[string]v1alpha1.NodePhase{"w1": preflight, "w2": pending}, requeue: requeueSlow},
					check: func(t *testing.T, d Decision) {
						msg := node(t, d, "w1").Message
						assert.Contains(t, msg, "1 of 1 already unavailable: w9")
						assert.Contains(t, d.Status.Rollout.Message, "w9")
					},
				},
				{
					name: "budget raised", after: 10 * time.Second,
					change: func(in *Input) { in.Budget = 2 },
					want: want{nodes: map[string]v1alpha1.NodePhase{"w1": applying},
						actions: acts(act(ActionApplyNoReboot, "w1")), requeue: requeueFast},
				},
			},
		},
		{
			name: "reboot with policy Never pauses",
			in: func() Input {
				in := newInput([]DesiredNode{worker("w1")}, map[string]Observation{"w1": needsReboot("machine.install.disk")})
				in.Policy.RebootPolicy = v1alpha1.RebootPolicyNever
				in.ApprovedDigest = digestA
				return in
			},
			steps: []step{
				{
					name: "start", want: want{actions: acts(act(ActionPin, "")), events: evs(ReasonRolloutStarted), requeue: requeueFast},
					check: func(t *testing.T, d Decision) { assert.True(t, d.Status.Rollout.RequiresReboot) },
				},
				{
					name: "pause", after: 5 * time.Second,
					want: want{rollout: rolloutPaused, nodes: map[string]v1alpha1.NodePhase{"w1": paused},
						events: evs(ReasonRebootDisabled),
						conds: map[string]metav1.ConditionStatus{
							v1alpha1.ConditionRebootRequired: condTrue, v1alpha1.ConditionStalled: condTrue,
							v1alpha1.ConditionApprovalRequired: condFalse,
						}},
					check: func(t *testing.T, d Decision) {
						n := node(t, d, "w1")
						assert.Contains(t, n.Message, "needs a reboot and reboots are disabled")
						assert.Equal(t, n.RebootPaths, []string{"machine.install.disk"})
						assert.Contains(t, cond(t, d, v1alpha1.ConditionRebootRequired).Message, "machine.install.disk")
						assert.Equal(t, cond(t, d, v1alpha1.ConditionStalled).Reason, ReasonRebootDisabled)
					},
				},
				{name: "no repeated event", after: time.Minute,
					want: want{rollout: rolloutPaused, nodes: map[string]v1alpha1.NodePhase{"w1": paused}}},
			},
		},
		{
			name: "awaiting approval keeps strict order and ignores a stale digest",
			in: func() Input {
				return newInput([]DesiredNode{worker("a"), worker("b"), worker("c")},
					map[string]Observation{"a": live(), "b": needsReboot("machine.kernel.args"), "c": live()})
			},
			steps: []step{
				{
					name: "start", want: want{actions: acts(act(ActionPin, "")), events: evs(ReasonRolloutStarted), requeue: requeueFast,
						conds: map[string]metav1.ConditionStatus{v1alpha1.ConditionApprovalRequired: condTrue}},
				},
				{name: "live node before it proceeds", after: 5 * time.Second,
					want: want{nodes: map[string]v1alpha1.NodePhase{"a": applying, "b": pending, "c": pending},
						actions: acts(act(ActionApplyNoReboot, "a")), requeue: requeueFast}},
				{name: "a active", after: 5 * time.Second,
					change: func(in *Input) { in.Nodes["a"] = healthy() },
					want:   want{nodes: map[string]v1alpha1.NodePhase{"a": verifying}, requeue: requeueSlow}},
				{
					name: "b awaits approval, c waits behind it", after: 30 * time.Second,
					want: want{rollout: rolloutApproval,
						nodes:  map[string]v1alpha1.NodePhase{"a": completed, "b": awaitingAppr, "c": pending},
						events: evs(ReasonNodeCompleted, ReasonApprovalRequired),
						conds: map[string]metav1.ConditionStatus{
							v1alpha1.ConditionApprovalRequired: condTrue, v1alpha1.ConditionRebootRequired: condTrue,
							v1alpha1.ConditionReconciling: condFalse, v1alpha1.ConditionStalled: condFalse,
						}},
					check: func(t *testing.T, d Decision) {
						c := cond(t, d, v1alpha1.ConditionApprovalRequired)
						assert.Contains(t, c.Message, digestA)
						assert.Equal(t, c.Reason, "AwaitingApproval")
						assert.Contains(t, node(t, d, "b").Message, digestA)
					},
				},
				{name: "nothing repeats", after: time.Minute,
					want: want{rollout: rolloutApproval, nodes: map[string]v1alpha1.NodePhase{"b": awaitingAppr}}},
				{
					name: "approval for another digest is ignored", after: time.Minute,
					change: func(in *Input) { in.ApprovedDigest = digestB; in.Cluster.HoldsLease = true },
					want: want{rollout: rolloutApproval, nodes: map[string]v1alpha1.NodePhase{"b": awaitingAppr},
						conds: map[string]metav1.ConditionStatus{v1alpha1.ConditionApprovalRequired: condTrue}},
				},
				{
					name: "approved", after: time.Minute,
					change: func(in *Input) { in.ApprovedDigest = digestA },
					want: want{rollout: progressing, nodes: map[string]v1alpha1.NodePhase{"b": draining, "c": pending},
						actions: acts(act(ActionCordon, "b"), act(ActionDrainStep, "b")),
						events:  evs(ReasonNodeDraining), requeue: requeueFast,
						conds: map[string]metav1.ConditionStatus{v1alpha1.ConditionApprovalRequired: condFalse}},
				},
			},
		},
		{
			name: "full disruptive path reboots exactly once",
			in: func() Input {
				in := disruptiveInput()
				in.Cluster.HoldsLease = false
				return in
			},
			steps: []step{
				{name: "start", want: want{actions: acts(act(ActionPin, "")), events: evs(ReasonRolloutStarted), requeue: requeueFast}},
				{name: "acquire lease", after: 5 * time.Second,
					want: want{nodes: map[string]v1alpha1.NodePhase{"w1": preflight},
						actions: acts(act(ActionAcquireLease, "")), requeue: requeueSlow}},
				{
					name: "cordon and drain", after: 10 * time.Second,
					change: func(in *Input) { in.Cluster.HoldsLease = true },
					want: want{nodes: map[string]v1alpha1.NodePhase{"w1": draining},
						actions: acts(act(ActionCordon, "w1"), act(ActionDrainStep, "w1")),
						events:  evs(ReasonNodeDraining), requeue: requeueFast},
					check: func(t *testing.T, d Decision) { assert.True(t, node(t, d, "w1").CordonedByController) },
				},
				{
					name: "drain blocked", after: 5 * time.Second,
					change: func(in *Input) {
						obs(in, "w1", func(o *Observation) {
							o.Unschedulable = true
							o.DrainBlockedBy = []string{"tenant/vm-1"}
						})
					},
					want:  want{actions: acts(act(ActionDrainStep, "w1")), requeue: requeueFast},
					check: func(t *testing.T, d Decision) { assert.Contains(t, node(t, d, "w1").Message, "tenant/vm-1") },
				},
				{
					name: "drained, stage and reboot", after: 5 * time.Second,
					change: func(in *Input) {
						obs(in, "w1", func(o *Observation) { o.DrainDone, o.DrainBlockedBy = true, nil })
					},
					want: want{nodes: map[string]v1alpha1.NodePhase{"w1": rebooting},
						actions: acts(act(ActionApplyStaged, "w1"), act(ActionReboot, "w1")),
						events:  evs(ReasonNodeRebooting), requeue: requeueFast},
					check: func(t *testing.T, d Decision) { assert.Equal(t, node(t, d, "w1").BootID, "boot-1") },
				},
				{name: "restart before the reboot shows", after: 5 * time.Second,
					want: want{nodes: map[string]v1alpha1.NodePhase{"w1": rebooting}, requeue: requeueFast}},
				{name: "node down", after: 30 * time.Second,
					change: func(in *Input) { in.Nodes["w1"] = Observation{} },
					want:   want{nodes: map[string]v1alpha1.NodePhase{"w1": rebooting}, requeue: requeueFast}},
				{
					name: "booting with a new boot ID", after: time.Minute,
					change: func(in *Input) {
						in.Nodes["w1"] = Observation{TalosReachable: true, BootID: "boot-2", Unschedulable: true}
					},
					want: want{nodes: map[string]v1alpha1.NodePhase{"w1": recovering}, requeue: requeueFast},
				},
				{
					name: "staged configuration active", after: 10 * time.Second,
					change: func(in *Input) {
						o := healthy()
						o.BootID, o.Unschedulable = "boot-2", true
						in.Nodes["w1"] = o
					},
					want: want{nodes: map[string]v1alpha1.NodePhase{"w1": verifying}, requeue: requeueSlow},
				},
				{name: "reboot stabilisation is longer", after: 30 * time.Second,
					want: want{nodes: map[string]v1alpha1.NodePhase{"w1": verifying}, requeue: requeueSlow}},
				{
					name: "verified, uncordon", after: 30 * time.Second,
					want: want{rollout: progressing, nodes: map[string]v1alpha1.NodePhase{"w1": completed},
						actions: acts(act(ActionUncordon, "w1")), events: evs(ReasonNodeCompleted), requeue: requeueFast},
				},
				{name: "uncordon failed, retried", after: 5 * time.Second,
					want: want{rollout: progressing, actions: acts(act(ActionUncordon, "w1")), requeue: requeueFast}},
				{
					name: "uncordoned, rollout completes", after: 5 * time.Second,
					change: func(in *Input) { obs(in, "w1", func(o *Observation) { o.Unschedulable = false }) },
					want: want{rollout: rolloutDone, nodes: map[string]v1alpha1.NodePhase{"w1": inSync},
						actions: acts(act(ActionUnpin, ""), act(ActionReleaseLease, "")),
						events:  evs(ReasonRolloutCompleted),
						conds:   map[string]metav1.ConditionStatus{v1alpha1.ConditionRebootRequired: condFalse}},
					check: func(t *testing.T, d Decision) { assert.False(t, node(t, d, "w1").CordonedByController) },
				},
			},
			after: func(t *testing.T, ds []Decision) {
				assert.Equal(t, count(ds, ActionReboot, "w1"), 1)
				assert.Equal(t, count(ds, ActionApplyStaged, "w1"), 1)
			},
		},
		{
			name: "an already cordoned node is not uncordoned",
			in: func() Input {
				in := disruptiveInput()
				obs(&in, "w1", func(o *Observation) { o.Unschedulable = true })
				return in
			},
			steps: []step{
				{name: "start", want: want{actions: acts(act(ActionPin, "")), events: evs(ReasonRolloutStarted), requeue: requeueFast}},
				{
					name: "drain without cordon", after: 5 * time.Second,
					want: want{nodes: map[string]v1alpha1.NodePhase{"w1": draining},
						actions: acts(act(ActionDrainStep, "w1")), events: evs(ReasonNodeDraining), requeue: requeueFast},
					check: func(t *testing.T, d Decision) { assert.False(t, node(t, d, "w1").CordonedByController) },
				},
				{name: "reboot", after: 5 * time.Second,
					change: func(in *Input) { obs(in, "w1", func(o *Observation) { o.DrainDone = true }) },
					want: want{actions: acts(act(ActionApplyStaged, "w1"), act(ActionReboot, "w1")),
						events: evs(ReasonNodeRebooting), requeue: requeueFast}},
				{
					name: "back and active", after: 2 * time.Minute,
					change: func(in *Input) {
						o := healthy()
						o.BootID, o.Unschedulable = "boot-2", true
						in.Nodes["w1"] = o
					},
					want: want{nodes: map[string]v1alpha1.NodePhase{"w1": verifying}, requeue: requeueSlow},
				},
				{name: "complete, still cordoned", after: time.Minute,
					want: want{rollout: rolloutDone, nodes: map[string]v1alpha1.NodePhase{"w1": inSync},
						actions: acts(act(ActionUnpin, ""), act(ActionReleaseLease, "")),
						events:  evs(ReasonNodeCompleted, ReasonRolloutCompleted)}},
			},
			after: func(t *testing.T, ds []Decision) {
				assert.Equal(t, count(ds, ActionUncordon, "w1"), 0)
				assert.Equal(t, count(ds, ActionCordon, "w1"), 0)
			},
		},
		{
			name: "drain timeout fails and a resume keeps the cordon",
			in:   disruptiveInput,
			steps: []step{
				startDisruptive()[0],
				startDisruptive()[1],
				{
					name: "blocked", after: 5 * time.Second,
					change: func(in *Input) {
						obs(in, "w1", func(o *Observation) {
							o.Unschedulable = true
							o.DrainBlockedBy = []string{"kubevirt/vm-1"}
						})
					},
					want: want{actions: acts(act(ActionDrainStep, "w1")), requeue: requeueFast},
				},
				{
					name: "timeout", after: 30 * time.Minute,
					want: want{rollout: rolloutPaused, nodes: map[string]v1alpha1.NodePhase{"w1": failed},
						events: evs(ReasonNodeFailed),
						conds:  map[string]metav1.ConditionStatus{v1alpha1.ConditionStalled: condTrue}},
					check: func(t *testing.T, d Decision) {
						n := node(t, d, "w1")
						assert.Contains(t, n.Message, "kubevirt/vm-1")
						assert.Contains(t, n.Message, "stays cordoned")
						assert.True(t, n.CordonedByController)
					},
				},
				{
					name: "resume drains again without cordoning", after: time.Minute,
					change: func(in *Input) { in.ResumeRequested = true },
					want: want{rollout: progressing, nodes: map[string]v1alpha1.NodePhase{"w1": draining},
						actions: acts(act(ActionDrainStep, "w1")),
						events:  evs(ReasonRolloutResumed, ReasonNodeDraining), requeue: requeueFast},
					check: func(t *testing.T, d Decision) { assert.True(t, node(t, d, "w1").CordonedByController) },
				},
			},
		},
		{
			name: "node does not come back after the reboot",
			in:   disruptiveInput,
			steps: append(startDisruptive(), step{
				name: "reboot timeout", after: 20 * time.Minute,
				change: func(in *Input) { in.Nodes["w1"] = Observation{} },
				want: want{rollout: rolloutPaused, nodes: map[string]v1alpha1.NodePhase{"w1": failed},
					events: evs(ReasonNodeFailed)},
				check: func(t *testing.T, d Decision) {
					assert.Contains(t, node(t, d, "w1").Message, "did not come back within 20m0s")
					assert.Contains(t, node(t, d, "w1").Message, "stays cordoned")
				},
			}),
		},
		{
			name: "staging or reboot failed, resume reboots only through the full path",
			in:   disruptiveInput,
			steps: append(startDisruptive(),
				step{
					// Talos accepted the reboot, so it is never issued again.
					name: "same boot ID at timeout", after: 20 * time.Minute,
					change: acknowledge("w1"),
					want:   want{nodes: map[string]v1alpha1.NodePhase{"w1": failed}, events: evs(ReasonNodeFailed)},
					check: func(t *testing.T, d Decision) {
						assert.Contains(t, node(t, d, "w1").Message, "boot ID unchanged")
					},
				},
				step{
					name: "resume re-preflights and drains, no reboot yet", after: time.Minute,
					change: func(in *Input) {
						in.ResumeRequested = true
						obs(in, "w1", func(o *Observation) { o.DrainDone = false })
					},
					want: want{nodes: map[string]v1alpha1.NodePhase{"w1": draining},
						actions: acts(act(ActionDrainStep, "w1")),
						events:  evs(ReasonRolloutResumed, ReasonNodeDraining), requeue: requeueFast},
				},
				step{
					name: "drained again, reboot again", after: 5 * time.Second,
					change: func(in *Input) { obs(in, "w1", func(o *Observation) { o.DrainDone = true }) },
					want: want{nodes: map[string]v1alpha1.NodePhase{"w1": rebooting},
						actions: acts(act(ActionApplyStaged, "w1"), act(ActionReboot, "w1")),
						events:  evs(ReasonNodeRebooting), requeue: requeueFast},
				},
			),
			after: func(t *testing.T, ds []Decision) {
				assert.Equal(t, count(ds, ActionReboot, "w1"), 2)
			},
		},
		{
			name: "node returns without the staged configuration",
			in:   disruptiveInput,
			steps: append(startDisruptive(), step{
				name: "old configuration after reboot", after: 3 * time.Minute,
				change: func(in *Input) {
					o := needsReboot("machine.kernel.args")
					o.BootID, o.Unschedulable = "boot-2", true
					in.Nodes["w1"] = o
				},
				want: want{rollout: rolloutPaused, nodes: map[string]v1alpha1.NodePhase{"w1": failed},
					events: evs(ReasonNodeFailed)},
				check: func(t *testing.T, d Decision) {
					assert.Contains(t, node(t, d, "w1").Message, "staged configuration is not active")
				},
			}),
		},
		{
			name: "controller node is refused until the controller moves",
			in: func() Input {
				in := disruptiveInput()
				in.Cluster.ControllerNode = "w1"
				return in
			},
			steps: []step{
				startDisruptive()[0],
				{
					name: "pause", after: 5 * time.Second,
					want: want{rollout: rolloutPaused, nodes: map[string]v1alpha1.NodePhase{"w1": paused},
						events: evs(ReasonControllerNode),
						conds:  map[string]metav1.ConditionStatus{v1alpha1.ConditionStalled: condTrue}},
					check: func(t *testing.T, d Decision) {
						assert.Equal(t, cond(t, d, v1alpha1.ConditionStalled).Reason, ReasonControllerNode)
					},
				},
				{
					name: "controller moved", after: time.Minute,
					change: func(in *Input) { in.Cluster.ControllerNode = "w2" },
					want: want{rollout: progressing, nodes: map[string]v1alpha1.NodePhase{"w1": draining},
						actions: acts(act(ActionCordon, "w1"), act(ActionDrainStep, "w1")),
						events:  evs(ReasonNodeDraining), requeue: requeueFast,
						conds: map[string]metav1.ConditionStatus{v1alpha1.ConditionStalled: condFalse}},
				},
			},
		},
		{
			name: "single control plane is refused and verified after a manual reboot",
			in: func() Input {
				in := newInput([]DesiredNode{controlPlane("cp1")},
					map[string]Observation{"cp1": etcd(needsReboot("machine.network.interfaces"))})
				in.ApprovedDigest = digestA
				in.Cluster.HoldsLease = true
				in.Cluster.EtcdMembers, in.Cluster.EtcdHealthyMembers = 1, 1
				return in
			},
			steps: []step{
				{name: "start", want: want{actions: acts(act(ActionPin, "")), events: evs(ReasonRolloutStarted), requeue: requeueFast}},
				{
					name: "pause", after: 5 * time.Second,
					want: want{rollout: rolloutPaused, nodes: map[string]v1alpha1.NodePhase{"cp1": paused},
						events: evs(ReasonSingleControlPlane)},
					check: func(t *testing.T, d Decision) {
						assert.Equal(t, node(t, d, "cp1").Message, "single control-plane node, reboot it by hand")
					},
				},
				{name: "still paused", after: time.Hour,
					want: want{rollout: rolloutPaused, nodes: map[string]v1alpha1.NodePhase{"cp1": paused}}},
				{
					name: "rebooted by hand", after: time.Hour,
					change: func(in *Input) {
						o := etcd(healthy())
						o.BootID = "boot-2"
						in.Nodes["cp1"] = o
					},
					want: want{rollout: progressing, nodes: map[string]v1alpha1.NodePhase{"cp1": verifying}, requeue: requeueSlow},
				},
				{name: "verified", after: time.Minute,
					want: want{rollout: rolloutDone, actions: acts(act(ActionUnpin, ""), act(ActionReleaseLease, "")),
						events: evs(ReasonNodeCompleted, ReasonRolloutCompleted)}},
			},
			after: func(t *testing.T, ds []Decision) {
				assert.Equal(t, count(ds, ActionReboot, "cp1"), 0)
				assert.Equal(t, count(ds, ActionDrainStep, "cp1"), 0)
			},
		},
		{
			name: "single control plane takes a live change",
			in: func() Input {
				in := newInput([]DesiredNode{controlPlane("cp1")}, map[string]Observation{"cp1": etcd(live())})
				in.Cluster.EtcdMembers, in.Cluster.EtcdHealthyMembers = 1, 1
				return in
			},
			steps: []step{
				{name: "start", want: want{actions: acts(act(ActionPin, "")), events: evs(ReasonRolloutStarted), requeue: requeueFast}},
				{name: "apply", want: want{nodes: map[string]v1alpha1.NodePhase{"cp1": applying},
					actions: acts(act(ActionApplyNoReboot, "cp1")), requeue: requeueFast}},
			},
		},
		{
			name: "control plane waits for etcd quorum margin",
			in: func() Input {
				in := newInput([]DesiredNode{controlPlane("cp1"), controlPlane("cp2"), controlPlane("cp3")},
					map[string]Observation{
						"cp1": etcd(needsReboot("machine.kernel.args")),
						"cp2": etcd(healthy()), "cp3": etcd(healthy()),
					})
				in.ApprovedDigest = digestA
				in.Cluster.HoldsLease = true
				in.Cluster.EtcdHealthyMembers = 2
				return in
			},
			steps: []step{
				{name: "start", want: want{actions: acts(act(ActionPin, "")), events: evs(ReasonRolloutStarted), requeue: requeueFast}},
				{
					name: "wait for quorum", after: 5 * time.Second,
					want:  want{rollout: progressing, nodes: map[string]v1alpha1.NodePhase{"cp1": preflight}, requeue: requeueSlow},
					check: func(t *testing.T, d Decision) { assert.Contains(t, node(t, d, "cp1").Message, "etcd quorum") },
				},
				{
					name: "all members healthy", after: 10 * time.Second,
					change: func(in *Input) { in.Cluster.EtcdHealthyMembers = 3 },
					want: want{nodes: map[string]v1alpha1.NodePhase{"cp1": draining},
						actions: acts(act(ActionCordon, "cp1"), act(ActionDrainStep, "cp1")),
						events:  evs(ReasonNodeDraining), requeue: requeueFast},
				},
			},
		},
		{
			name: "approval revoked while draining stops before the reboot",
			in:   disruptiveInput,
			steps: []step{
				startDisruptive()[0],
				startDisruptive()[1],
				{
					name: "drained but no longer approved", after: 5 * time.Second,
					change: func(in *Input) {
						in.ApprovedDigest = ""
						obs(in, "w1", func(o *Observation) { o.Unschedulable, o.DrainDone = true, true })
					},
					want: want{rollout: rolloutApproval, nodes: map[string]v1alpha1.NodePhase{"w1": awaitingAppr},
						events: evs(ReasonApprovalRequired)},
					check: func(t *testing.T, d Decision) { assert.True(t, node(t, d, "w1").CordonedByController) },
				},
			},
		},
		{
			name: "a node not installed yet does not block completion",
			in: func() Input {
				return newInput([]DesiredNode{worker("w1"), worker("w2")}, map[string]Observation{"w1": live()})
			},
			steps: []step{
				{name: "start", want: want{nodes: map[string]v1alpha1.NodePhase{"w1": pending, "w2": awaitingNode},
					actions: acts(act(ActionPin, "")), events: evs(ReasonRolloutStarted), requeue: requeueFast}},
				{name: "apply", want: want{actions: acts(act(ActionApplyNoReboot, "w1")), requeue: requeueFast}},
				{name: "active", after: 5 * time.Second,
					change: func(in *Input) { in.Nodes["w1"] = healthy() },
					want:   want{requeue: requeueSlow}},
				{
					name: "complete", after: 30 * time.Second,
					want: want{rollout: rolloutDone, nodes: map[string]v1alpha1.NodePhase{"w1": inSync, "w2": awaitingNode},
						actions: acts(act(ActionUnpin, "")), events: evs(ReasonNodeCompleted, ReasonRolloutCompleted),
						conds: map[string]metav1.ConditionStatus{v1alpha1.ConditionReady: condTrue}},
					check: func(t *testing.T, d Decision) {
						assert.Contains(t, cond(t, d, v1alpha1.ConditionReady).Message, "not yet installed: w2")
					},
				},
				{name: "idle while it is missing", after: time.Minute,
					want: want{nodes: map[string]v1alpha1.NodePhase{"w2": awaitingNode},
						conds: map[string]metav1.ConditionStatus{v1alpha1.ConditionReady: condTrue}}},
				{name: "installed with an older configuration", after: time.Minute,
					change: func(in *Input) { in.Nodes["w2"] = live() },
					want: want{rollout: progressing, nodes: map[string]v1alpha1.NodePhase{"w2": pending},
						actions: acts(act(ActionPin, "")), events: evs(ReasonRolloutStarted), requeue: requeueFast}},
			},
		},
		{
			name: "a node removed from the source is dropped from status",
			in: func() Input {
				in := newInput([]DesiredNode{worker("w1")}, map[string]Observation{"w1": healthy()})
				in.Status.Nodes = []v1alpha1.NodeStatus{
					{Name: "gone", Phase: inSync},
					{Name: "w1", Phase: inSync},
				}
				return in
			},
			steps: []step{{
				name: "drop", want: want{events: evs(ReasonNodeRemoved)},
				check: func(t *testing.T, d Decision) {
					require.Len(t, d.Status.Nodes, 1)
					assert.Equal(t, d.Status.Nodes[0].Name, "w1")
					assert.Contains(t, d.Events[0].Message, "gone")
				},
			}},
		},
		{
			name: "a digest that differs from the pinned rollout pauses",
			in: func() Input {
				return newInput([]DesiredNode{worker("w1")}, map[string]Observation{"w1": live()})
			},
			steps: []step{
				{name: "start", want: want{actions: acts(act(ActionPin, "")), events: evs(ReasonRolloutStarted), requeue: requeueFast}},
				{
					name: "mismatch", after: 5 * time.Second,
					change: func(in *Input) { in.Desired.Digest = digestB },
					want: want{rollout: rolloutPaused, nodes: map[string]v1alpha1.NodePhase{"w1": pending},
						events: evs(ReasonDigestMismatch),
						conds:  map[string]metav1.ConditionStatus{v1alpha1.ConditionStalled: condTrue}},
					check: func(t *testing.T, d Decision) {
						assert.Equal(t, cond(t, d, v1alpha1.ConditionStalled).Reason, ReasonDigestMismatch)
						assert.True(t, d.Events[0].Warning)
					},
				},
				{name: "no repeated event", after: time.Minute,
					want: want{rollout: rolloutPaused}},
			},
		},
		{
			name: "workers go before control planes, then by name",
			in: func() Input {
				return newInput([]DesiredNode{controlPlane("cp-a"), worker("w-b"), worker("w-a")},
					map[string]Observation{"cp-a": etcd(live()), "w-b": live(), "w-a": live()})
			},
			steps: []step{
				{
					name: "start", want: want{actions: acts(act(ActionPin, "")), events: evs(ReasonRolloutStarted), requeue: requeueFast},
					check: func(t *testing.T, d Decision) {
						var names []string
						for _, n := range d.Status.Nodes {
							names = append(names, n.Name)
						}
						assert.Equal(t, names, []string{"w-a", "w-b", "cp-a"})
					},
				},
				{name: "first worker", want: want{actions: acts(act(ActionApplyNoReboot, "w-a")), requeue: requeueFast}},
			},
		},
		{
			name: "messages and reboot paths are bounded",
			in: func() Input {
				var paths []string
				for i := range 15 {
					paths = append(paths, fmt.Sprintf("machine.path%02d", i))
				}
				in := disruptiveInput()
				in.Nodes["w1"] = needsReboot(paths...)
				in.Cluster.ChecksPassing = false
				in.Cluster.ChecksMessage = strings.Repeat("ø", 1000)
				return in
			},
			steps: []step{
				{name: "start", want: want{actions: acts(act(ActionPin, "")), events: evs(ReasonRolloutStarted), requeue: requeueFast}},
				{
					name: "waiting on checks", after: 5 * time.Second,
					want: want{nodes: map[string]v1alpha1.NodePhase{"w1": preflight}, requeue: requeueSlow,
						conds: map[string]metav1.ConditionStatus{v1alpha1.ConditionHealthy: condFalse}},
					check: func(t *testing.T, d Decision) {
						n := node(t, d, "w1")
						assert.Len(t, n.RebootPaths, maxRebootPaths)
						assert.LessOrEqual(t, utf8.RuneCountInString(n.Message), maxMessage)
						assert.LessOrEqual(t, utf8.RuneCountInString(d.Status.Rollout.Message), maxMessage)
						for _, c := range d.Status.Conditions {
							assert.LessOrEqual(t, utf8.RuneCountInString(c.Message), maxMessage, c.Type)
						}
					},
				},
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

// TestDecideRestart calls Decide a second time after every step with the
// persisted status and unchanged observations, as after a restart or a failed
// action. Actions taken on entry to a phase must not appear again.
func TestDecideRestart(t *testing.T) {
	once := []ActionType{ActionPin, ActionApplyNoReboot, ActionApplyStaged, ActionReboot}
	tests := []struct {
		name  string
		in    Input
		steps []func(in *Input)
	}{
		{
			name: "disruptive",
			in:   disruptiveInput(),
			steps: []func(in *Input){
				nil, // start
				nil, // cordon and drain
				func(in *Input) {
					obs(in, "w1", func(o *Observation) { o.Unschedulable, o.DrainDone = true, true })
				},
				func(in *Input) { in.Nodes["w1"] = Observation{} },
				func(in *Input) {
					o := healthy()
					o.BootID, o.Unschedulable = "boot-2", true
					in.Nodes["w1"] = o
				},
			},
		},
		{
			name:  "live",
			in:    newInput([]DesiredNode{worker("w1")}, map[string]Observation{"w1": live()}),
			steps: []func(in *Input){nil, nil, func(in *Input) { in.Nodes["w1"] = healthy() }},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := tt.in
			var all []Decision
			for i, f := range tt.steps {
				in.Now = in.Now.Add(5 * time.Second)
				if f != nil {
					f(&in)
				}
				first := Decide(in)
				in.Status = first.Status
				in.Now = in.Now.Add(time.Second)
				second := Decide(in)
				for _, a := range second.Actions {
					for _, b := range first.Actions {
						if a == b {
							assert.False(t, slices.Contains(once, a.Type), "step %d repeated %v", i, a)
						}
					}
				}
				for _, e := range second.Events {
					for _, f := range first.Events {
						assert.NotEqual(t, e.Reason, f.Reason, "step %d repeated an event", i)
					}
				}
				in.Status = second.Status
				all = append(all, first, second)
			}
			if tt.name == "disruptive" {
				assert.Equal(t, count(all, ActionReboot, "w1"), 1)
			}
		})
	}
}
