package rollout

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
	committing   = v1alpha1.NodeCommitting
	outOfSync    = v1alpha1.NodeOutOfSync
	draining     = v1alpha1.NodeDraining
	staging      = v1alpha1.NodeStaging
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

	// tryTimeout is 2*healthTimeout + stabilization + tryMargin with the defaults.
	tryTimeout = 22*time.Minute + 30*time.Second
)

func worker(name string) DesiredNode {
	return DesiredNode{Name: name, Address: name + ".example", Role: "worker", Digest: "digest-" + name}
}

func controlPlane(name string) DesiredNode {
	return DesiredNode{Name: name, Address: name + ".example", Role: roleControlPlane, Digest: "digest-" + name}
}

// healthy is a node that runs and persists the desired configuration.
func healthy() Observation {
	return Observation{TalosReachable: true, InSync: true, PersistedInSync: true, BootID: "boot-1", TalosHealthy: true, KubeReady: true}
}

// live is a node whose active and persisted configuration both differ, without
// a reboot being needed.
func live() Observation {
	o := healthy()
	o.InSync, o.PersistedInSync = false, false
	return o
}

// tried is a node mid-try: the desired configuration is active but not persisted.
func tried() Observation {
	o := healthy()
	o.PersistedInSync = false
	return o
}

func needsReboot(paths ...string) Observation {
	o := live()
	o.NeedsReboot = true
	o.RebootPaths = paths
	return o
}

// staged is the node after a staged apply: persisted but not active.
func staged(o Observation) Observation {
	o.PersistedInSync = true
	return o
}

func etcd(o Observation) Observation {
	o.EtcdMember, o.EtcdHealthy, o.APIServerReady = true, true, true
	return o
}

func changes(n int) []v1alpha1.ConfigChange {
	out := make([]v1alpha1.ConfigChange, n)
	for i := range out {
		out[i] = v1alpha1.ConfigChange{Path: fmt.Sprintf("machine.path%02d", i), Class: "Live"}
	}
	return out
}

func newInput(nodes []DesiredNode, obs map[string]Observation) Input {
	return Input{
		Now:     t0,
		Policy:  v1alpha1.RolloutPolicy{RebootPolicy: v1alpha1.RebootPolicyManual},
		Budget:  1,
		Mode:    v1alpha1.ModeReconcile,
		Desired: Desired{Revision: "rev-1", Digest: digestA, Nodes: nodes},
		Nodes:   obs,
		Cluster: ClusterObservation{EtcdMembers: 3, EtcdHealthyMembers: 3, ChecksPassing: true},
	}
}

func act(t ActionType, node string) Action { return Action{Type: t, Node: node} }

// try is the ApplyTry action with the try timeout the defaults give.
func try(node string) Action {
	return Action{Type: ActionApplyTry, Node: node, TryTimeout: tryTimeout}
}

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

// ackDryRuns marks every unacknowledged dry run as accepted, as the controller
// does once the call succeeds; a rejected one keeps its error. Other actions
// are acknowledged explicitly with acknowledge, since whether Talos accepted
// them is what a scenario tests.
func ackDryRuns(st *v1alpha1.MachineConfigSetStatus) {
	for i := range st.Nodes {
		la := st.Nodes[i].LastAction
		if la == nil || la.Type != string(ActionDryRun) || la.Acknowledged || la.Error != "" {
			continue
		}
		ack := *la
		ack.Acknowledged = true
		st.Nodes[i].LastAction = &ack
	}
}

// reject records that Talos refused the node's last action.
// reject records that the node refused the last action's bytes.
func reject(name, err string) func(in *Input) {
	return recordError(name, err, true)
}

// transientError records a transport failure of the last action.
func transientError(name, err string) func(in *Input) {
	return recordError(name, err, false)
}

func recordError(name, err string, rejected bool) func(in *Input) {
	return func(in *Input) {
		for i := range in.Status.Nodes {
			if in.Status.Nodes[i].Name == name && in.Status.Nodes[i].LastAction != nil {
				la := *in.Status.Nodes[i].LastAction
				la.Error = err
				la.Rejected = rejected
				in.Status.Nodes[i].LastAction = &la
			}
		}
	}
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
	// noAck leaves a dry run issued in this step unacknowledged, as after a
	// crash before the call returned.
	noAck bool
}

// run drives Decide across steps, feeding each returned status into the next
// step as the controller would after persisting it and, unless the step says
// otherwise, acknowledging a dry run. Every step also checks that Decide is
// deterministic and leaves its input alone.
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
		in.Status = *d.Status.DeepCopy()
		if !s.noAck {
			ackDryRuns(&in.Status)
		}
		in.ResumeRequested = false
	}
	return out
}

func (w want) verify(t *testing.T, label string, d Decision) {
	t.Helper()
	// The deadline, boot ID and forfeit fields are asserted by their own
	// tests; a scenario that does not expect them compares the rest.
	got := slices.Clone(d.Actions)
	for i := range got {
		if i < len(w.actions) && w.actions[i].Deadline.IsZero() && w.actions[i].ExpectBootID == "" && !w.actions[i].ForfeitEtcd {
			got[i].Deadline, got[i].ExpectBootID, got[i].ForfeitEtcd = time.Time{}, "", false
		}
	}
	assert.Equal(t, got, w.actions, label+": actions")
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

// startDisruptive are the steps every rollout of w1 begins with when the node
// needs a reboot that is approved and the lease is held: up to and including
// the reboot.
func startDisruptive() []step {
	return []step{
		{
			name: "start",
			want: want{rollout: progressing, nodes: map[string]v1alpha1.NodePhase{"w1": pending},
				actions: acts(act(ActionPin, "")), events: evs(ReasonRolloutStarted), requeue: requeueFast},
		},
		{
			name: "dry run", after: 5 * time.Second,
			want: want{nodes: map[string]v1alpha1.NodePhase{"w1": preflight},
				actions: acts(act(ActionDryRun, "w1")), requeue: requeueFast},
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
			name: "drained, stage", after: 5 * time.Second,
			change: func(in *Input) {
				obs(in, "w1", func(o *Observation) { o.Unschedulable, o.DrainDone = true, true })
			},
			want: want{nodes: map[string]v1alpha1.NodePhase{"w1": staging},
				actions: acts(act(ActionApplyStaged, "w1")), requeue: requeueFast},
		},
		{
			name: "staged, reboot", after: 5 * time.Second,
			change: func(in *Input) { in.Nodes["w1"] = staged(in.Nodes["w1"]) },
			want: want{nodes: map[string]v1alpha1.NodePhase{"w1": rebooting},
				actions: acts(act(ActionReboot, "w1")), events: evs(ReasonNodeRebooting), requeue: requeueFast},
			check: func(t *testing.T, d Decision) {
				assert.Equal(t, node(t, d, "w1").BootID, "boot-1")
				assert.Equal(t, node(t, d, "w1").RebootCount, int32(1))
			},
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
						assert.True(t, node(t, d, "w1").PersistedInSync)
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
			name: "DiffOnly reports what a rollout would change and applies nothing",
			in: func() Input {
				o := needsReboot("machine.kernel.args")
				o.Changes, o.ChangeCount = changes(40), 40
				in := newInput([]DesiredNode{worker("w1"), controlPlane("cp1")},
					map[string]Observation{"w1": o, "cp1": etcd(healthy())})
				in.Mode = v1alpha1.ModeDiffOnly
				return in
			},
			steps: []step{
				{
					name: "report",
					want: want{nodes: map[string]v1alpha1.NodePhase{"w1": outOfSync, "cp1": inSync},
						conds: map[string]metav1.ConditionStatus{
							v1alpha1.ConditionReady: condFalse, v1alpha1.ConditionReconciling: condFalse,
							v1alpha1.ConditionStalled: condFalse,
						}},
					check: func(t *testing.T, d Decision) {
						assert.Nil(t, d.Status.Rollout)
						assert.Equal(t, d.Status.LastAppliedDigest, "")
						n := node(t, d, "w1")
						assert.Len(t, n.Changes, maxChanges)
						assert.Equal(t, n.Changes[0], v1alpha1.ConfigChange{Path: "machine.path00", Class: "Live"})
						assert.Equal(t, n.ChangeCount, int32(40))
						assert.True(t, n.RebootRequired)
						assert.Equal(t, n.RebootPaths, []string{"machine.kernel.args"})
						assert.False(t, n.PersistedInSync)
						assert.Equal(t, n.Message, "40 path(s) differ; a reboot would be needed; spec.mode is DiffOnly, nothing is applied")
						c := cond(t, d, v1alpha1.ConditionReady)
						assert.Equal(t, c.Reason, ReasonDiffOnly)
						assert.Contains(t, c.Message, "1 node(s) differ from Git and spec.mode is DiffOnly: w1")
					},
				},
				{
					name: "an unset mode reports too", after: time.Minute,
					change: func(in *Input) { in.Mode = "" },
					want: want{nodes: map[string]v1alpha1.NodePhase{"w1": outOfSync},
						conds: map[string]metav1.ConditionStatus{v1alpha1.ConditionReady: condFalse}},
					check: func(t *testing.T, d Decision) { assert.Nil(t, d.Status.Rollout) },
				},
				{
					name: "Reconcile starts the rollout", after: time.Minute,
					change: func(in *Input) { in.Mode = v1alpha1.ModeReconcile },
					want: want{rollout: progressing, nodes: map[string]v1alpha1.NodePhase{"w1": pending, "cp1": inSync},
						actions: acts(act(ActionPin, "")), events: evs(ReasonRolloutStarted), requeue: requeueFast},
					check: func(t *testing.T, d Decision) { assert.True(t, d.Status.Rollout.RequiresReboot) },
				},
			},
		},
		{
			name: "DiffOnly during a rollout pauses it and emits nothing",
			in: func() Input {
				return newInput([]DesiredNode{worker("w1")}, map[string]Observation{"w1": live()})
			},
			steps: []step{
				{name: "start", want: want{actions: acts(act(ActionPin, "")), events: evs(ReasonRolloutStarted), requeue: requeueFast}},
				{
					name: "switched to DiffOnly", after: 5 * time.Second,
					change: func(in *Input) { in.Mode = v1alpha1.ModeDiffOnly },
					want: want{rollout: rolloutPaused, nodes: map[string]v1alpha1.NodePhase{"w1": pending},
						events: evs(ReasonDiffOnly),
						conds: map[string]metav1.ConditionStatus{
							v1alpha1.ConditionStalled: condTrue, v1alpha1.ConditionReady: condFalse,
							v1alpha1.ConditionReconciling: condFalse,
						}},
					check: func(t *testing.T, d Decision) {
						assert.True(t, d.Events[0].Warning)
						assert.Equal(t, cond(t, d, v1alpha1.ConditionStalled).Reason, ReasonDiffOnly)
						assert.Contains(t, d.Status.Rollout.Message, "DiffOnly")
					},
				},
				{name: "no repeated event", after: time.Minute,
					want: want{rollout: rolloutPaused, nodes: map[string]v1alpha1.NodePhase{"w1": pending}}},
				{
					name: "Reconcile continues without a resume", after: time.Minute,
					change: func(in *Input) { in.Mode = v1alpha1.ModeReconcile },
					want: want{rollout: progressing, nodes: map[string]v1alpha1.NodePhase{"w1": preflight},
						actions: acts(act(ActionDryRun, "w1")), requeue: requeueFast,
						conds: map[string]metav1.ConditionStatus{v1alpha1.ConditionStalled: condFalse}},
				},
			},
		},
		{
			name: "live change on a worker is tried, verified and committed",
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
					name: "dry run", after: 5 * time.Second, noAck: true,
					want: want{nodes: map[string]v1alpha1.NodePhase{"w1": preflight},
						actions: acts(act(ActionDryRun, "w1")), requeue: requeueFast},
					check: func(t *testing.T, d Decision) {
						assert.Equal(t, d.Status.Rollout.CurrentNode, "w1")
						la := lastAction(t, d, "w1")
						assert.Equal(t, la.Type, "DryRun")
						assert.Equal(t, la.Attempt, int32(1))
						assert.False(t, la.Acknowledged)
					},
				},
				{
					name: "restart before the dry run answered waits", after: 5 * time.Second,
					want: want{nodes: map[string]v1alpha1.NodePhase{"w1": preflight}, requeue: requeueFast},
				},
				{
					name: "accepted, try", after: 5 * time.Second,
					want: want{nodes: map[string]v1alpha1.NodePhase{"w1": applying},
						actions: acts(try("w1")), requeue: requeueFast},
					check: func(t *testing.T, d Decision) {
						assert.Equal(t, lastAction(t, d, "w1").Type, "ApplyTry")
					},
				},
				{
					name: "restart tries nothing again", after: 5 * time.Second,
					want: want{nodes: map[string]v1alpha1.NodePhase{"w1": applying}, requeue: requeueFast},
				},
				{
					name: "active, verify", after: 5 * time.Second,
					change: func(in *Input) { in.Nodes["w1"] = tried() },
					want: want{nodes: map[string]v1alpha1.NodePhase{"w1": verifying}, requeue: requeueSlow,
						conds: map[string]metav1.ConditionStatus{v1alpha1.ConditionHealthy: condTrue}},
				},
				{
					name: "still stabilising", after: 20 * time.Second,
					want: want{nodes: map[string]v1alpha1.NodePhase{"w1": verifying}, requeue: requeueSlow},
				},
				{
					name: "stable, commit", after: 10 * time.Second,
					want: want{nodes: map[string]v1alpha1.NodePhase{"w1": committing},
						actions: acts(act(ActionCommit, "w1")), requeue: requeueFast},
					check: func(t *testing.T, d Decision) {
						assert.False(t, node(t, d, "w1").PersistedInSync)
						assert.Equal(t, lastAction(t, d, "w1").Type, "Commit")
					},
				},
				{
					name: "restart commits nothing again", after: 5 * time.Second,
					want: want{nodes: map[string]v1alpha1.NodePhase{"w1": committing}, requeue: requeueFast},
				},
				{
					name: "persisted, complete", after: 5 * time.Second,
					change: func(in *Input) { in.Nodes["w1"] = healthy() },
					want: want{rollout: rolloutDone, nodes: map[string]v1alpha1.NodePhase{"w1": inSync, "cp1": inSync},
						actions: acts(act(ActionUnpin, "")), events: evs(ReasonNodeCompleted, ReasonRolloutCompleted),
						conds: map[string]metav1.ConditionStatus{
							v1alpha1.ConditionReady: condTrue, v1alpha1.ConditionReconciling: condFalse,
						}},
					check: func(t *testing.T, d Decision) {
						assert.Equal(t, d.Status.LastAppliedDigest, digestA)
						assert.Equal(t, d.Status.LastAppliedRevision, "rev-1")
						assert.NotNil(t, d.Status.Rollout.CompletedAt)
						n := node(t, d, "w1")
						assert.Equal(t, n.AppliedDigest, "digest-w1")
						assert.True(t, n.PersistedInSync)
						assert.Nil(t, n.Changes)
						assert.Equal(t, n.ChangeCount, int32(0))
					},
				},
				{
					name: "idle afterwards", after: time.Minute,
					want: want{rollout: rolloutDone, nodes: map[string]v1alpha1.NodePhase{"w1": inSync}},
				},
			},
			after: func(t *testing.T, ds []Decision) {
				assert.Equal(t, count(ds, ActionDryRun, "w1"), 1)
				assert.Equal(t, count(ds, ActionApplyTry, "w1"), 1)
				assert.Equal(t, count(ds, ActionCommit, "w1"), 1)
			},
		},
		{
			name: "a tried configuration that was persisted by someone else is not committed",
			in: func() Input {
				return newInput([]DesiredNode{worker("w1")}, map[string]Observation{"w1": live()})
			},
			steps: []step{
				{name: "start", want: want{actions: acts(act(ActionPin, "")), events: evs(ReasonRolloutStarted), requeue: requeueFast}},
				{name: "dry run", after: 5 * time.Second, want: want{actions: acts(act(ActionDryRun, "w1")), requeue: requeueFast}},
				{name: "try", after: 5 * time.Second, want: want{actions: acts(try("w1")), requeue: requeueFast}},
				{name: "active and persisted", after: 5 * time.Second,
					change: func(in *Input) { in.Nodes["w1"] = healthy() },
					want:   want{nodes: map[string]v1alpha1.NodePhase{"w1": verifying}, requeue: requeueSlow}},
				{name: "complete", after: 30 * time.Second,
					want: want{rollout: rolloutDone, nodes: map[string]v1alpha1.NodePhase{"w1": inSync},
						actions: acts(act(ActionUnpin, "")), events: evs(ReasonNodeCompleted, ReasonRolloutCompleted)}},
			},
			after: func(t *testing.T, ds []Decision) { assert.Equal(t, count(ds, ActionCommit, "w1"), 0) },
		},
		{
			name: "a node that is active but not persisted is verified, then committed without a dry run",
			in: func() Input {
				return newInput([]DesiredNode{worker("w1")}, map[string]Observation{"w1": tried()})
			},
			steps: []step{
				{
					name: "start",
					want: want{rollout: progressing, nodes: map[string]v1alpha1.NodePhase{"w1": pending},
						actions: acts(act(ActionPin, "")), events: evs(ReasonRolloutStarted), requeue: requeueFast},
					check: func(t *testing.T, d Decision) {
						n := node(t, d, "w1")
						assert.False(t, n.PersistedInSync)
						assert.False(t, n.RebootRequired)
					},
				},
				{
					name: "verifying, not committed yet", after: 5 * time.Second,
					want: want{nodes: map[string]v1alpha1.NodePhase{"w1": verifying}, requeue: requeueSlow,
						conds: map[string]metav1.ConditionStatus{v1alpha1.ConditionHealthy: condTrue}},
				},
				{
					name: "unhealthy resets stabilisation and nothing is committed", after: 20 * time.Second,
					change: func(in *Input) { obs(in, "w1", func(o *Observation) { o.KubeReady = false }) },
					want: want{nodes: map[string]v1alpha1.NodePhase{"w1": verifying}, requeue: requeueSlow,
						conds: map[string]metav1.ConditionStatus{v1alpha1.ConditionHealthy: condFalse}},
				},
				{
					name: "healthy again", after: 10 * time.Second,
					change: func(in *Input) { obs(in, "w1", func(o *Observation) { o.KubeReady = true }) },
					want:   want{nodes: map[string]v1alpha1.NodePhase{"w1": verifying}, requeue: requeueSlow},
				},
				{
					name: "stable, commit", after: 30 * time.Second,
					want: want{nodes: map[string]v1alpha1.NodePhase{"w1": committing},
						actions: acts(act(ActionCommit, "w1")), requeue: requeueFast},
				},
				{
					name: "persisted", after: 5 * time.Second,
					change: func(in *Input) { in.Nodes["w1"] = healthy() },
					want: want{rollout: rolloutDone, nodes: map[string]v1alpha1.NodePhase{"w1": inSync},
						actions: acts(act(ActionUnpin, "")), events: evs(ReasonNodeCompleted, ReasonRolloutCompleted)},
				},
			},
			after: func(t *testing.T, ds []Decision) {
				assert.Equal(t, count(ds, ActionDryRun, "w1"), 0)
				assert.Equal(t, count(ds, ActionApplyTry, "w1"), 0)
				assert.Equal(t, count(ds, ActionCommit, "w1"), 1)
			},
		},
		{
			name: "a rejected dry run pauses and a resume runs it again",
			in: func() Input {
				return newInput([]DesiredNode{worker("w1")}, map[string]Observation{"w1": live()})
			},
			steps: []step{
				{name: "start", want: want{actions: acts(act(ActionPin, "")), events: evs(ReasonRolloutStarted), requeue: requeueFast}},
				{name: "dry run", after: 5 * time.Second, noAck: true,
					want: want{actions: acts(act(ActionDryRun, "w1")), requeue: requeueFast}},
				{
					name: "rejected", after: 5 * time.Second,
					change: reject("w1", "machine.network.interfaces: unknown interface"),
					want: want{rollout: rolloutPaused, nodes: map[string]v1alpha1.NodePhase{"w1": paused},
						events: evs(ReasonDryRunRejected),
						conds:  map[string]metav1.ConditionStatus{v1alpha1.ConditionStalled: condTrue, v1alpha1.ConditionReady: condFalse}},
					check: func(t *testing.T, d Decision) {
						assert.True(t, d.Events[0].Warning)
						assert.Equal(t, cond(t, d, v1alpha1.ConditionStalled).Reason, ReasonDryRunRejected)
						assert.Contains(t, node(t, d, "w1").Message, "rejected the configuration: machine.network.interfaces: unknown interface")
						assert.Equal(t, lastAction(t, d, "w1").Type, "DryRun")
					},
				},
				{name: "stays paused without repeating", after: time.Minute,
					want: want{rollout: rolloutPaused, nodes: map[string]v1alpha1.NodePhase{"w1": paused}}},
				{
					name: "resume runs the dry run again", after: time.Minute,
					change: func(in *Input) { in.ResumeRequested = true },
					want: want{rollout: progressing, nodes: map[string]v1alpha1.NodePhase{"w1": preflight},
						actions: acts(act(ActionDryRun, "w1")), events: evs(ReasonRolloutResumed), requeue: requeueFast,
						conds: map[string]metav1.ConditionStatus{v1alpha1.ConditionStalled: condFalse}},
					check: func(t *testing.T, d Decision) {
						la := lastAction(t, d, "w1")
						assert.Equal(t, la.Attempt, int32(1))
						assert.Equal(t, la.Error, "")
					},
				},
				{name: "accepted, try", after: 5 * time.Second,
					want: want{nodes: map[string]v1alpha1.NodePhase{"w1": applying}, actions: acts(try("w1")), requeue: requeueFast}},
			},
		},
		{
			name: "a try reverted during verification fails at once",
			in: func() Input {
				return newInput([]DesiredNode{worker("w1")}, map[string]Observation{"w1": live()})
			},
			steps: []step{
				{name: "start", want: want{actions: acts(act(ActionPin, "")), events: evs(ReasonRolloutStarted), requeue: requeueFast}},
				{name: "dry run", after: 5 * time.Second, want: want{actions: acts(act(ActionDryRun, "w1")), requeue: requeueFast}},
				{name: "try", after: 5 * time.Second, want: want{actions: acts(try("w1")), requeue: requeueFast}},
				{name: "active", after: 5 * time.Second,
					change: func(in *Input) { in.Nodes["w1"] = tried() },
					want:   want{nodes: map[string]v1alpha1.NodePhase{"w1": verifying}, requeue: requeueSlow}},
				{
					name: "reverted", after: 10 * time.Second,
					change: func(in *Input) { in.Nodes["w1"] = live() },
					want: want{rollout: rolloutPaused, nodes: map[string]v1alpha1.NodePhase{"w1": failed},
						events: evs(ReasonNodeFailed),
						conds:  map[string]metav1.ConditionStatus{v1alpha1.ConditionStalled: condTrue}},
					check: func(t *testing.T, d Decision) {
						assert.Contains(t, node(t, d, "w1").Message, "reverted the tried configuration during verification")
					},
				},
			},
			after: func(t *testing.T, ds []Decision) { assert.Equal(t, count(ds, ActionCommit, "w1"), 0) },
		},
		{
			name: "a try reverted before the commit fails",
			in: func() Input {
				return newInput([]DesiredNode{worker("w1")}, map[string]Observation{"w1": live()})
			},
			steps: []step{
				{name: "start", want: want{actions: acts(act(ActionPin, "")), events: evs(ReasonRolloutStarted), requeue: requeueFast}},
				{name: "dry run", after: 5 * time.Second, want: want{actions: acts(act(ActionDryRun, "w1")), requeue: requeueFast}},
				{name: "try", after: 5 * time.Second, want: want{actions: acts(try("w1")), requeue: requeueFast}},
				{name: "active", after: 5 * time.Second,
					change: func(in *Input) { in.Nodes["w1"] = tried() },
					want:   want{nodes: map[string]v1alpha1.NodePhase{"w1": verifying}, requeue: requeueSlow}},
				{name: "commit", after: 30 * time.Second,
					want: want{nodes: map[string]v1alpha1.NodePhase{"w1": committing}, actions: acts(act(ActionCommit, "w1")), requeue: requeueFast}},
				{
					name: "reverted", after: 5 * time.Second,
					change: func(in *Input) { in.Nodes["w1"] = live() },
					want: want{rollout: rolloutPaused, nodes: map[string]v1alpha1.NodePhase{"w1": failed},
						events: evs(ReasonNodeFailed)},
					check: func(t *testing.T, d Decision) {
						assert.Contains(t, node(t, d, "w1").Message, "reverted the tried configuration before it was committed")
					},
				},
			},
		},
		{
			name: "health timeout fails the node and a resume starts over with a dry run",
			in: func() Input {
				return newInput([]DesiredNode{worker("w1")}, map[string]Observation{"w1": live()})
			},
			steps: []step{
				{name: "start", want: want{actions: acts(act(ActionPin, "")), events: evs(ReasonRolloutStarted), requeue: requeueFast}},
				{name: "dry run", after: 5 * time.Second, want: want{actions: acts(act(ActionDryRun, "w1")), requeue: requeueFast}},
				{name: "try", after: 5 * time.Second, want: want{actions: acts(try("w1")), requeue: requeueFast}},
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
						assert.Contains(t, node(t, d, "w1").Message, "not active 10m0s after the try")
					},
				},
				{name: "stays failed", after: time.Minute,
					want: want{rollout: rolloutPaused, nodes: map[string]v1alpha1.NodePhase{"w1": failed}}},
				{
					name: "resume", after: time.Minute,
					change: func(in *Input) { in.ResumeRequested = true },
					want: want{rollout: progressing, nodes: map[string]v1alpha1.NodePhase{"w1": preflight},
						actions: acts(act(ActionDryRun, "w1")), events: evs(ReasonRolloutResumed),
						requeue: requeueFast,
						conds:   map[string]metav1.ConditionStatus{v1alpha1.ConditionStalled: condFalse}},
				},
				{name: "try again", after: 5 * time.Second,
					want: want{nodes: map[string]v1alpha1.NodePhase{"w1": applying}, actions: acts(try("w1")), requeue: requeueFast}},
			},
		},
		{
			name: "a timed-out try is re-observed before it fails",
			in: func() Input {
				return newInput([]DesiredNode{worker("w1")}, map[string]Observation{"w1": live()})
			},
			steps: []step{
				{name: "start", want: want{actions: acts(act(ActionPin, "")), events: evs(ReasonRolloutStarted), requeue: requeueFast}},
				{name: "dry run", want: want{actions: acts(act(ActionDryRun, "w1")), requeue: requeueFast}},
				{name: "try", want: want{actions: acts(try("w1")), requeue: requeueFast}},
				{name: "late but active", after: time.Hour,
					change: func(in *Input) { in.Nodes["w1"] = tried() },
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
				{name: "dry run", want: want{actions: acts(act(ActionDryRun, "w1")), requeue: requeueFast}},
				{name: "try", want: want{actions: acts(try("w1")), requeue: requeueFast}},
				{name: "active", after: 5 * time.Second,
					change: func(in *Input) { in.Nodes["w1"] = tried() },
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
			after: func(t *testing.T, ds []Decision) { assert.Equal(t, count(ds, ActionCommit, "w1"), 0) },
		},
		{
			name: "a control plane is not healthy until its kube-apiserver is ready",
			in: func() Input {
				return newInput([]DesiredNode{controlPlane("cp1")}, map[string]Observation{"cp1": etcd(live())})
			},
			steps: []step{
				{name: "start", want: want{actions: acts(act(ActionPin, "")), events: evs(ReasonRolloutStarted), requeue: requeueFast}},
				{name: "dry run", after: 5 * time.Second, want: want{actions: acts(act(ActionDryRun, "cp1")), requeue: requeueFast}},
				{name: "try", after: 5 * time.Second, want: want{actions: acts(try("cp1")), requeue: requeueFast}},
				{
					name: "active but the API server is not ready", after: 5 * time.Second,
					change: func(in *Input) {
						o := etcd(tried())
						o.APIServerReady = false
						in.Nodes["cp1"] = o
					},
					want: want{nodes: map[string]v1alpha1.NodePhase{"cp1": verifying}, requeue: requeueSlow,
						conds: map[string]metav1.ConditionStatus{v1alpha1.ConditionHealthy: condFalse}},
					check: func(t *testing.T, d Decision) {
						assert.Nil(t, node(t, d, "cp1").HealthySince)
						assert.Contains(t, cond(t, d, v1alpha1.ConditionHealthy).Message, "kube-apiserver not ready on the node")
					},
				},
				{
					name: "ready", after: 10 * time.Second,
					change: func(in *Input) { obs(in, "cp1", func(o *Observation) { o.APIServerReady = true }) },
					want: want{nodes: map[string]v1alpha1.NodePhase{"cp1": verifying}, requeue: requeueSlow,
						conds: map[string]metav1.ConditionStatus{v1alpha1.ConditionHealthy: condTrue}},
				},
				{
					name: "not ready past the timeout", after: 10 * time.Minute,
					change: func(in *Input) { obs(in, "cp1", func(o *Observation) { o.APIServerReady = false }) },
					want: want{rollout: rolloutPaused, nodes: map[string]v1alpha1.NodePhase{"cp1": failed},
						events: evs(ReasonNodeFailed)},
					check: func(t *testing.T, d Decision) {
						assert.Contains(t, node(t, d, "cp1").Message, "not healthy within 10m0s: kube-apiserver not ready on the node")
					},
				},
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
				{name: "b dry run", want: want{actions: acts(act(ActionDryRun, "b")), requeue: requeueFast}},
				{name: "b tries", after: 5 * time.Second, want: want{actions: acts(try("b")), requeue: requeueFast}},
				{name: "a installed", after: 5 * time.Second,
					change: func(in *Input) { in.Nodes["a"] = live() },
					want: want{nodes: map[string]v1alpha1.NodePhase{"a": pending, "b": applying},
						requeue: requeueFast}},
				{name: "b active", after: 5 * time.Second,
					change: func(in *Input) { in.Nodes["b"] = tried() },
					want:   want{nodes: map[string]v1alpha1.NodePhase{"a": pending, "b": verifying}, requeue: requeueSlow}},
				{name: "b commits", after: 30 * time.Second,
					want: want{nodes: map[string]v1alpha1.NodePhase{"a": pending, "b": committing},
						actions: acts(act(ActionCommit, "b")), requeue: requeueFast}},
				{name: "b done, a starts", after: 5 * time.Second,
					change: func(in *Input) { in.Nodes["b"] = healthy() },
					want: want{nodes: map[string]v1alpha1.NodePhase{"a": preflight, "b": completed},
						actions: acts(act(ActionDryRun, "a")), events: evs(ReasonNodeCompleted),
						requeue: requeueFast}},
			},
		},
		{
			name: "cooldown holds the next node after one completes",
			in: func() Input {
				in := newInput([]DesiredNode{worker("a"), worker("b")}, map[string]Observation{"a": live(), "b": live()})
				in.Policy.Cooldown = metav1.Duration{Duration: time.Minute}
				return in
			},
			steps: []step{
				{name: "start", want: want{actions: acts(act(ActionPin, "")), events: evs(ReasonRolloutStarted), requeue: requeueFast}},
				{name: "a dry run", after: 5 * time.Second, want: want{actions: acts(act(ActionDryRun, "a")), requeue: requeueFast}},
				{name: "a tries", after: 5 * time.Second, want: want{actions: acts(try("a")), requeue: requeueFast}},
				{name: "a active", after: 5 * time.Second,
					change: func(in *Input) { in.Nodes["a"] = tried() },
					want:   want{nodes: map[string]v1alpha1.NodePhase{"a": verifying}, requeue: requeueSlow}},
				{name: "a commits", after: 30 * time.Second,
					want: want{actions: acts(act(ActionCommit, "a")), requeue: requeueFast}},
				{
					name: "a done, b cools down", after: 5 * time.Second,
					change: func(in *Input) { in.Nodes["a"] = healthy() },
					want: want{rollout: progressing, nodes: map[string]v1alpha1.NodePhase{"a": completed, "b": pending},
						events: evs(ReasonNodeCompleted), requeue: time.Minute,
						conds: map[string]metav1.ConditionStatus{v1alpha1.ConditionReconciling: condTrue, v1alpha1.ConditionStalled: condFalse}},
					check: func(t *testing.T, d Decision) {
						assert.Equal(t, d.Status.Rollout.CurrentNode, "")
						assert.Contains(t, d.Status.Rollout.Message, "cooling down for 1m0s")
					},
				},
				{
					name: "still cooling down", after: 20 * time.Second,
					want: want{rollout: progressing, nodes: map[string]v1alpha1.NodePhase{"b": pending}, requeue: 40 * time.Second},
				},
				{
					name: "b starts", after: 40 * time.Second,
					want: want{rollout: progressing, nodes: map[string]v1alpha1.NodePhase{"b": preflight},
						actions: acts(act(ActionDryRun, "b")), requeue: requeueFast},
					check: func(t *testing.T, d Decision) { assert.Equal(t, d.Status.Rollout.CurrentNode, "b") },
				},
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
				{name: "dry run before any gate", after: 5 * time.Second,
					want: want{nodes: map[string]v1alpha1.NodePhase{"w1": preflight, "w2": pending},
						actions: acts(act(ActionDryRun, "w1")), requeue: requeueFast}},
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
						actions: acts(try("w1")), requeue: requeueFast},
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
				{name: "dry run", after: 5 * time.Second, want: want{actions: acts(act(ActionDryRun, "w1")), requeue: requeueFast}},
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
				{name: "live node before it validates", after: 5 * time.Second,
					want: want{nodes: map[string]v1alpha1.NodePhase{"a": preflight, "b": pending, "c": pending},
						actions: acts(act(ActionDryRun, "a")), requeue: requeueFast}},
				{name: "a tries", after: 5 * time.Second,
					want: want{nodes: map[string]v1alpha1.NodePhase{"a": applying}, actions: acts(try("a")), requeue: requeueFast}},
				{name: "a active", after: 5 * time.Second,
					change: func(in *Input) { in.Nodes["a"] = tried() },
					want:   want{nodes: map[string]v1alpha1.NodePhase{"a": verifying}, requeue: requeueSlow}},
				{name: "a commits", after: 30 * time.Second,
					want: want{nodes: map[string]v1alpha1.NodePhase{"a": committing}, actions: acts(act(ActionCommit, "a")), requeue: requeueFast}},
				{name: "a done, b validates", after: 5 * time.Second,
					change: func(in *Input) { in.Nodes["a"] = healthy() },
					want: want{nodes: map[string]v1alpha1.NodePhase{"a": completed, "b": preflight, "c": pending},
						actions: acts(act(ActionDryRun, "b")), events: evs(ReasonNodeCompleted), requeue: requeueFast}},
				{
					name: "b awaits approval, c waits behind it", after: 5 * time.Second,
					want: want{rollout: rolloutApproval,
						nodes:  map[string]v1alpha1.NodePhase{"a": completed, "b": awaitingAppr, "c": pending},
						events: evs(ReasonApprovalRequired),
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
			after: func(t *testing.T, ds []Decision) { assert.Equal(t, count(ds, ActionDryRun, "b"), 1) },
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
				{name: "dry run", after: 5 * time.Second,
					want: want{nodes: map[string]v1alpha1.NodePhase{"w1": preflight},
						actions: acts(act(ActionDryRun, "w1")), requeue: requeueFast}},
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
					name: "drained, stage", after: 5 * time.Second,
					change: func(in *Input) {
						obs(in, "w1", func(o *Observation) { o.DrainDone, o.DrainBlockedBy = true, nil })
					},
					want: want{nodes: map[string]v1alpha1.NodePhase{"w1": staging},
						actions: acts(act(ActionApplyStaged, "w1")), requeue: requeueFast},
					check: func(t *testing.T, d Decision) { assert.Equal(t, node(t, d, "w1").BootID, "") },
				},
				{name: "restart before the stage shows", after: 5 * time.Second,
					want: want{nodes: map[string]v1alpha1.NodePhase{"w1": staging}, requeue: requeueFast}},
				{
					name: "staged, reboot", after: 5 * time.Second,
					change: func(in *Input) { in.Nodes["w1"] = staged(in.Nodes["w1"]) },
					want: want{nodes: map[string]v1alpha1.NodePhase{"w1": rebooting},
						actions: acts(act(ActionReboot, "w1")), events: evs(ReasonNodeRebooting), requeue: requeueFast},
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
					check: func(t *testing.T, d Decision) {
						n := node(t, d, "w1")
						assert.Equal(t, n.RebootCount, int32(0))
						assert.Equal(t, n.BootID, "")
						assert.False(t, n.RebootRequired)
					},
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
				assert.Equal(t, count(ds, ActionDryRun, "w1"), 1)
				assert.Equal(t, count(ds, ActionReboot, "w1"), 1)
				assert.Equal(t, count(ds, ActionApplyStaged, "w1"), 1)
				assert.Equal(t, count(ds, ActionCommit, "w1"), 0)
			},
		},
		{
			name: "a staged apply is verified before the reboot",
			in:   disruptiveInput,
			steps: append(startDisruptive()[:4],
				step{
					name: "stage accepted, not persisted yet", after: 5 * time.Second,
					change: acknowledge("w1"),
					want:   want{nodes: map[string]v1alpha1.NodePhase{"w1": staging}, requeue: requeueFast},
					check: func(t *testing.T, d Decision) {
						assert.Contains(t, node(t, d, "w1").Message, "waiting for the stage to take effect")
						assert.Equal(t, node(t, d, "w1").BootID, "")
					},
				},
				step{
					name: "still not persisted", after: time.Minute,
					want: want{nodes: map[string]v1alpha1.NodePhase{"w1": staging}, requeue: requeueFast},
				},
				step{
					name: "persisted, reboot", after: 5 * time.Second,
					change: func(in *Input) { in.Nodes["w1"] = staged(in.Nodes["w1"]) },
					want: want{nodes: map[string]v1alpha1.NodePhase{"w1": rebooting},
						actions: acts(act(ActionReboot, "w1")), events: evs(ReasonNodeRebooting), requeue: requeueFast},
				},
			),
			after: func(t *testing.T, ds []Decision) {
				assert.Equal(t, count(ds, ActionApplyStaged, "w1"), 1)
				assert.Equal(t, count(ds, ActionReboot, "w1"), 1)
			},
		},
		{
			name: "a staged apply that never persists fails",
			in:   disruptiveInput,
			steps: append(startDisruptive()[:4],
				step{
					name: "timeout", after: 10 * time.Minute,
					change: acknowledge("w1"),
					want: want{rollout: rolloutPaused, nodes: map[string]v1alpha1.NodePhase{"w1": failed},
						events: evs(ReasonNodeFailed)},
					check: func(t *testing.T, d Decision) {
						assert.Contains(t, node(t, d, "w1").Message, "staged configuration not persisted within 10m0s")
					},
				},
			),
			after: func(t *testing.T, ds []Decision) { assert.Equal(t, count(ds, ActionReboot, "w1"), 0) },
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
				{name: "dry run", after: 5 * time.Second, want: want{actions: acts(act(ActionDryRun, "w1")), requeue: requeueFast}},
				{
					name: "drain without cordon", after: 5 * time.Second,
					want: want{nodes: map[string]v1alpha1.NodePhase{"w1": draining},
						actions: acts(act(ActionDrainStep, "w1")), events: evs(ReasonNodeDraining), requeue: requeueFast},
					check: func(t *testing.T, d Decision) { assert.False(t, node(t, d, "w1").CordonedByController) },
				},
				{name: "stage", after: 5 * time.Second,
					change: func(in *Input) { obs(in, "w1", func(o *Observation) { o.DrainDone = true }) },
					want:   want{actions: acts(act(ActionApplyStaged, "w1")), requeue: requeueFast}},
				{name: "reboot", after: 5 * time.Second,
					change: func(in *Input) { in.Nodes["w1"] = staged(in.Nodes["w1"]) },
					want:   want{actions: acts(act(ActionReboot, "w1")), events: evs(ReasonNodeRebooting), requeue: requeueFast}},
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
			steps: append(startDisruptive()[:3],
				step{
					name: "blocked", after: 5 * time.Second,
					change: func(in *Input) {
						obs(in, "w1", func(o *Observation) {
							o.Unschedulable = true
							o.DrainBlockedBy = []string{"kubevirt/vm-1"}
						})
					},
					want: want{actions: acts(act(ActionDrainStep, "w1")), requeue: requeueFast},
				},
				step{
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
				step{
					name: "resume validates again", after: time.Minute,
					change: func(in *Input) { in.ResumeRequested = true },
					want: want{rollout: progressing, nodes: map[string]v1alpha1.NodePhase{"w1": preflight},
						actions: acts(act(ActionDryRun, "w1")), events: evs(ReasonRolloutResumed), requeue: requeueFast},
					check: func(t *testing.T, d Decision) { assert.True(t, node(t, d, "w1").CordonedByController) },
				},
				step{
					name: "drains again without cordoning", after: 5 * time.Second,
					want: want{nodes: map[string]v1alpha1.NodePhase{"w1": draining},
						actions: acts(act(ActionDrainStep, "w1")), events: evs(ReasonNodeDraining), requeue: requeueFast},
					check: func(t *testing.T, d Decision) { assert.True(t, node(t, d, "w1").CordonedByController) },
				},
			),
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
			name: "reboot failed, resume reboots only through the full path",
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
					name: "resume validates again", after: time.Minute,
					change: func(in *Input) {
						in.ResumeRequested = true
						obs(in, "w1", func(o *Observation) { o.DrainDone = false })
					},
					want: want{nodes: map[string]v1alpha1.NodePhase{"w1": preflight},
						actions: acts(act(ActionDryRun, "w1")), events: evs(ReasonRolloutResumed), requeue: requeueFast},
					check: func(t *testing.T, d Decision) {
						n := node(t, d, "w1")
						assert.Equal(t, n.RebootCount, int32(0))
						assert.Equal(t, n.BootID, "")
					},
				},
				step{
					name: "drains again, no reboot yet", after: 5 * time.Second,
					want: want{nodes: map[string]v1alpha1.NodePhase{"w1": draining},
						actions: acts(act(ActionDrainStep, "w1")), events: evs(ReasonNodeDraining), requeue: requeueFast},
				},
				step{
					name: "drained again, stage again", after: 5 * time.Second,
					change: func(in *Input) { obs(in, "w1", func(o *Observation) { o.DrainDone = true }) },
					want: want{nodes: map[string]v1alpha1.NodePhase{"w1": staging},
						actions: acts(act(ActionApplyStaged, "w1")), requeue: requeueFast},
				},
				step{
					name: "staged again, reboot again", after: 5 * time.Second,
					want: want{nodes: map[string]v1alpha1.NodePhase{"w1": rebooting},
						actions: acts(act(ActionReboot, "w1")), events: evs(ReasonNodeRebooting), requeue: requeueFast},
					check: func(t *testing.T, d Decision) { assert.Equal(t, node(t, d, "w1").RebootCount, int32(1)) },
				},
			),
			after: func(t *testing.T, ds []Decision) {
				assert.Equal(t, count(ds, ActionReboot, "w1"), 2)
				assert.Equal(t, count(ds, ActionApplyStaged, "w1"), 2)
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
			steps: append(startDisruptive()[:2],
				step{
					name: "pause", after: 5 * time.Second,
					want: want{rollout: rolloutPaused, nodes: map[string]v1alpha1.NodePhase{"w1": paused},
						events: evs(ReasonControllerNode),
						conds:  map[string]metav1.ConditionStatus{v1alpha1.ConditionStalled: condTrue}},
					check: func(t *testing.T, d Decision) {
						assert.Equal(t, cond(t, d, v1alpha1.ConditionStalled).Reason, ReasonControllerNode)
					},
				},
				step{
					name: "controller moved", after: time.Minute,
					change: func(in *Input) { in.Cluster.ControllerNode = "w2" },
					want: want{rollout: progressing, nodes: map[string]v1alpha1.NodePhase{"w1": draining},
						actions: acts(act(ActionCordon, "w1"), act(ActionDrainStep, "w1")),
						events:  evs(ReasonNodeDraining), requeue: requeueFast,
						conds: map[string]metav1.ConditionStatus{v1alpha1.ConditionStalled: condFalse}},
				},
			),
			after: func(t *testing.T, ds []Decision) { assert.Equal(t, count(ds, ActionDryRun, "w1"), 1) },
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
				{name: "dry run", after: 5 * time.Second, want: want{actions: acts(act(ActionDryRun, "cp1")), requeue: requeueFast}},
				{
					name: "pause", after: 5 * time.Second,
					want: want{rollout: rolloutPaused, nodes: map[string]v1alpha1.NodePhase{"cp1": paused},
						events: evs(ReasonSingleControlPlane)},
					check: func(t *testing.T, d Decision) {
						assert.Equal(t, node(t, d, "cp1").Message, "single control-plane node of the cluster the controller runs in, reboot it by hand")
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
				assert.Equal(t, count(ds, ActionCommit, "cp1"), 0)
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
				{name: "dry run", want: want{actions: acts(act(ActionDryRun, "cp1")), requeue: requeueFast}},
				{name: "try", want: want{nodes: map[string]v1alpha1.NodePhase{"cp1": applying},
					actions: acts(try("cp1")), requeue: requeueFast}},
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
				{name: "dry run", after: 5 * time.Second, want: want{actions: acts(act(ActionDryRun, "cp1")), requeue: requeueFast}},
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
			name: "a learner's live change does not wait for a quorum margin",
			in: func() Input {
				o := etcd(live())
				o.EtcdLearner = true
				in := newInput([]DesiredNode{controlPlane("cp1")}, map[string]Observation{"cp1": o})
				in.Cluster.EtcdHealthyMembers = 2
				return in
			},
			steps: []step{
				{name: "start", want: want{actions: acts(act(ActionPin, "")), events: evs(ReasonRolloutStarted), requeue: requeueFast}},
				{name: "dry run", after: 5 * time.Second, want: want{actions: acts(act(ActionDryRun, "cp1")), requeue: requeueFast}},
				{name: "try", after: 5 * time.Second,
					want: want{nodes: map[string]v1alpha1.NodePhase{"cp1": applying}, actions: acts(try("cp1")), requeue: requeueFast}},
			},
		},
		{
			name: "a voting member's live change waits for a quorum margin",
			in: func() Input {
				in := newInput([]DesiredNode{controlPlane("cp1")}, map[string]Observation{"cp1": etcd(live())})
				in.Cluster.EtcdHealthyMembers = 2
				return in
			},
			steps: []step{
				{name: "start", want: want{actions: acts(act(ActionPin, "")), events: evs(ReasonRolloutStarted), requeue: requeueFast}},
				{name: "dry run", after: 5 * time.Second, want: want{actions: acts(act(ActionDryRun, "cp1")), requeue: requeueFast}},
				{
					name: "wait", after: 5 * time.Second,
					want: want{nodes: map[string]v1alpha1.NodePhase{"cp1": preflight}, requeue: requeueSlow},
					check: func(t *testing.T, d Decision) {
						assert.Contains(t, node(t, d, "cp1").Message, "2 of 3 healthy, 1 remain without it, need 2")
					},
				},
			},
		},
		{
			name: "approval revoked while draining stops before the reboot",
			in:   disruptiveInput,
			steps: append(startDisruptive()[:3],
				step{
					name: "drained but no longer approved", after: 5 * time.Second,
					change: func(in *Input) {
						in.ApprovedDigest = ""
						obs(in, "w1", func(o *Observation) { o.Unschedulable, o.DrainDone = true, true })
					},
					want: want{rollout: rolloutApproval, nodes: map[string]v1alpha1.NodePhase{"w1": awaitingAppr},
						events: evs(ReasonApprovalRequired)},
					check: func(t *testing.T, d Decision) { assert.True(t, node(t, d, "w1").CordonedByController) },
				},
			),
			after: func(t *testing.T, ds []Decision) { assert.Equal(t, count(ds, ActionApplyStaged, "w1"), 0) },
		},
		{
			name: "a node not installed yet does not block completion",
			in: func() Input {
				return newInput([]DesiredNode{worker("w1"), worker("w2")}, map[string]Observation{"w1": live()})
			},
			steps: []step{
				{name: "start", want: want{nodes: map[string]v1alpha1.NodePhase{"w1": pending, "w2": awaitingNode},
					actions: acts(act(ActionPin, "")), events: evs(ReasonRolloutStarted), requeue: requeueFast}},
				{name: "dry run", want: want{actions: acts(act(ActionDryRun, "w1")), requeue: requeueFast}},
				{name: "try", want: want{actions: acts(try("w1")), requeue: requeueFast}},
				{name: "active", after: 5 * time.Second,
					change: func(in *Input) { in.Nodes["w1"] = tried() },
					want:   want{requeue: requeueSlow}},
				{name: "commit", after: 30 * time.Second,
					want: want{actions: acts(act(ActionCommit, "w1")), requeue: requeueFast}},
				{
					name: "complete", after: 5 * time.Second,
					change: func(in *Input) { in.Nodes["w1"] = healthy() },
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
				{name: "first worker", want: want{actions: acts(act(ActionDryRun, "w-a")), requeue: requeueFast}},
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
				{name: "dry run", after: 5 * time.Second, want: want{actions: acts(act(ActionDryRun, "w1")), requeue: requeueFast}},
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
	once := []ActionType{ActionPin, ActionDryRun, ActionApplyTry, ActionCommit, ActionApplyStaged, ActionReboot}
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
				nil, // dry run
				nil, // cordon and drain
				func(in *Input) {
					obs(in, "w1", func(o *Observation) { o.Unschedulable, o.DrainDone = true, true })
				},
				func(in *Input) { in.Nodes["w1"] = staged(in.Nodes["w1"]) },
				func(in *Input) { in.Nodes["w1"] = Observation{} },
				func(in *Input) {
					o := healthy()
					o.BootID, o.Unschedulable = "boot-2", true
					in.Nodes["w1"] = o
				},
			},
		},
		{
			name: "live",
			in:   newInput([]DesiredNode{worker("w1")}, map[string]Observation{"w1": live()}),
			steps: []func(in *Input){
				nil, // start
				nil, // dry run
				nil, // try
				func(in *Input) { in.Nodes["w1"] = tried() },
				func(in *Input) { in.Now = in.Now.Add(30 * time.Second) }, // stabilised, commit
				func(in *Input) { in.Nodes["w1"] = healthy() },
			},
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
				in.Status = *second.Status.DeepCopy()
				ackDryRuns(&in.Status)
				all = append(all, first, second)
			}
			switch tt.name {
			case "disruptive":
				assert.Equal(t, count(all, ActionReboot, "w1"), 1)
				assert.Equal(t, count(all, ActionApplyStaged, "w1"), 1)
			case "live":
				assert.Equal(t, count(all, ActionApplyTry, "w1"), 1)
				assert.Equal(t, count(all, ActionCommit, "w1"), 1)
			}
		})
	}
}
