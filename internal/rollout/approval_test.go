package rollout

import (
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
)

// approvalGateInput is a one-worker reboot rollout whose dry run passed, one
// decision away from the drain.
func approvalGateInput(t *testing.T) Input {
	t.Helper()
	in := disruptiveInput()
	d := Decide(in)
	require.Equal(t, acts(act(ActionPin, "")), d.Actions)
	in.Status, in.Now = d.Status, in.Now.Add(5*time.Second)
	d = Decide(in)
	require.Equal(t, acts(act(ActionDryRun, "w1")), d.Actions)
	in.Status = *d.Status.DeepCopy()
	ackDryRuns(&in.Status)
	in.Now = in.Now.Add(5 * time.Second)
	return in
}

// recordClaim does what the controller does before the first disruptive
// action: it writes the rollout's approval claim to the node's META.
func recordClaim(t *testing.T, in *Input, d Decision, name string) {
	t.Helper()
	require.NotNil(t, d.Status.Rollout)
	c := d.Status.Rollout.Approval
	require.NotNil(t, c, "approval claim")
	obs(in, name, func(o *Observation) {
		o.ApprovalRecords = append(o.ApprovalRecords, ApprovalRecord{Digest: c.Digest, ID: c.ID, Run: c.Run})
	})
}

func TestApprovalAppliesToOneRun(t *testing.T) {
	earlier := ApprovalRecord{Digest: digestA, Run: "1700000000000000000"}
	tests := []struct {
		name    string
		id      string
		claim   *v1alpha1.ApprovalClaim
		records []ApprovalRecord
		foreign bool
		// drains is true when the node goes on to its drain.
		drains     bool
		wantPhase  v1alpha1.NodePhase
		wantReason string // of ApprovalRequired, or of Stalled for a pause
		wantClaim  *v1alpha1.ApprovalClaim
	}{
		{
			name:       "an unused approval is claimed by the run that uses it",
			drains:     true,
			wantPhase:  draining,
			wantReason: "Approved",
			wantClaim:  &v1alpha1.ApprovalClaim{Digest: digestA, Run: "claim-now"},
		},
		{
			name:       "an approval an earlier run used needs a new ID",
			records:    []ApprovalRecord{earlier},
			wantPhase:  awaitingAppr,
			wantReason: ReasonApprovalUsed,
		},
		{
			name:       "a record of another approval does not count",
			records:    []ApprovalRecord{{Digest: digestB, Run: "1"}, {Digest: digestA, ID: "other", Run: "2"}},
			drains:     true,
			wantPhase:  draining,
			wantReason: "Approved",
			wantClaim:  &v1alpha1.ApprovalClaim{Digest: digestA, Run: "claim-now"},
		},
		{
			name:       "a new ID approves the run again",
			id:         "second",
			records:    []ApprovalRecord{earlier},
			drains:     true,
			wantPhase:  draining,
			wantReason: "Approved",
			wantClaim:  &v1alpha1.ApprovalClaim{Digest: digestA, ID: "second", Run: "claim-now"},
		},
		{
			name:       "the run's own record lets it go on, as after a restart",
			claim:      &v1alpha1.ApprovalClaim{Digest: digestA, Run: earlier.Run},
			records:    []ApprovalRecord{earlier},
			drains:     true,
			wantPhase:  draining,
			wantReason: "Approved",
			wantClaim:  &v1alpha1.ApprovalClaim{Digest: digestA, Run: earlier.Run},
		},
		{
			name:       "a claim of another run does not make the record its own",
			claim:      &v1alpha1.ApprovalClaim{Digest: digestA, Run: "1800000000000000000"},
			records:    []ApprovalRecord{earlier},
			wantPhase:  awaitingAppr,
			wantReason: ReasonApprovalUsed,
		},
		{
			name:       "a claim of an earlier ID is replaced by one for the ID in effect",
			id:         "second",
			claim:      &v1alpha1.ApprovalClaim{Digest: digestA, Run: earlier.Run},
			records:    []ApprovalRecord{earlier},
			drains:     true,
			wantPhase:  draining,
			wantReason: "Approved",
			wantClaim:  &v1alpha1.ApprovalClaim{Digest: digestA, ID: "second", Run: "claim-now"},
		},
		{
			name:       "a META key another tool uses pauses the node",
			foreign:    true,
			wantPhase:  paused,
			wantReason: ReasonApprovalRecord,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := approvalGateInput(t)
			in.ApprovalID = tt.id
			if tt.claim != nil {
				in.Status.Rollout.Approval = tt.claim
			}
			obs(&in, "w1", func(o *Observation) {
				o.ApprovalRecords = tt.records
				o.ApprovalKeyForeign = tt.foreign
			})
			d := Decide(in)
			assert.Equal(t, tt.wantPhase, node(t, d, "w1").Phase)
			if tt.drains {
				assert.Equal(t, acts(act(ActionCordon, "w1"), act(ActionDrainStep, "w1")), d.Actions)
			} else {
				assert.Empty(t, d.Actions)
			}
			if tt.wantPhase == paused {
				assert.Equal(t, tt.wantReason, cond(t, d, v1alpha1.ConditionStalled).Reason)
			} else {
				assert.Equal(t, tt.wantReason, cond(t, d, v1alpha1.ConditionApprovalRequired).Reason)
			}
			want := tt.wantClaim
			if want != nil && want.Run == "claim-now" {
				want = &v1alpha1.ApprovalClaim{Digest: want.Digest, ID: want.ID,
					Run: strconv.FormatInt(in.Now.UnixNano(), 10), ClaimedAt: metav1.NewTime(in.Now)}
			}
			if want != nil && tt.claim != nil && want.Run == tt.claim.Run {
				want = tt.claim
			}
			if want == nil {
				want = tt.claim
			}
			assert.Equal(t, want, d.Status.Rollout.Approval)
		})
	}
}

func TestApprovalUsedMessageNamesRunAndNode(t *testing.T) {
	in := approvalGateInput(t)
	obs(&in, "w1", func(o *Observation) {
		o.ApprovalRecords = []ApprovalRecord{{Digest: digestA, Run: "42"}}
	})
	d := Decide(in)
	msg := node(t, d, "w1").Message
	assert.Contains(t, msg, "was used by run 42, recorded on node w1")
	assert.Contains(t, msg, "set a new spec.rollout.approvedReboot.id")
	c := cond(t, d, v1alpha1.ConditionApprovalRequired)
	assert.Equal(t, metav1.ConditionTrue, c.Status)
	assert.Equal(t, msg, c.Message)
	assert.Equal(t, v1alpha1.RolloutAwaitingApproval, d.Status.Rollout.Phase)
}

// A rollout that completed under an approval and becomes due again with the
// same digest, as after drift, asks for a new approval.
func TestApprovalNotReusedByDrift(t *testing.T) {
	in := approvalGateInput(t)
	d := Decide(in)
	require.Equal(t, draining, node(t, d, "w1").Phase)
	recordClaim(t, &in, d, "w1")
	claim := *d.Status.Rollout.Approval

	// The run completes: the node rebooted into the configuration.
	in.Status = d.Status
	obs(&in, "w1", func(o *Observation) { o.Unschedulable, o.DrainDone = true, true })
	in.Now = in.Now.Add(5 * time.Second)
	d = Decide(in)
	require.Equal(t, acts(act(ActionApplyStaged, "w1")), d.Actions)
	in.Status, in.Now = d.Status, in.Now.Add(5*time.Second)
	in.Nodes["w1"] = staged(in.Nodes["w1"])
	d = Decide(in)
	require.Equal(t, acts(act(ActionReboot, "w1")), d.Actions)
	in.Status, in.Now = d.Status, in.Now.Add(time.Minute)
	records := in.Nodes["w1"].ApprovalRecords
	in.Nodes["w1"] = healthy()
	obs(&in, "w1", func(o *Observation) { o.BootID, o.Unschedulable, o.ApprovalRecords = "boot-2", true, records })
	for range 8 {
		d = Decide(in)
		in.Status, in.Now = d.Status, in.Now.Add(time.Minute)
		if d.Status.Rollout.Phase == rolloutDone {
			break
		}
		obs(&in, "w1", func(o *Observation) { o.Unschedulable = false })
	}
	require.Equal(t, rolloutDone, d.Status.Rollout.Phase)
	assert.Equal(t, &claim, d.Status.Rollout.Approval, "a completed rollout keeps the claim it ran under")

	// Drift: the node runs something else again, and the same digest is due.
	in.Nodes["w1"] = needsReboot("machine.kernel.args")
	obs(&in, "w1", func(o *Observation) { o.ApprovalRecords = records })
	d = Decide(in)
	require.Equal(t, acts(act(ActionPin, "")), d.Actions)
	assert.Nil(t, d.Status.Rollout.Approval, "a new run starts without a claim")
	in.Status, in.Now = d.Status, in.Now.Add(5*time.Second)
	d = Decide(in)
	require.Equal(t, acts(act(ActionDryRun, "w1")), d.Actions)
	in.Status = *d.Status.DeepCopy()
	ackDryRuns(&in.Status)
	in.Now = in.Now.Add(5 * time.Second)
	d = Decide(in)
	assert.Equal(t, awaitingAppr, node(t, d, "w1").Phase)
	assert.Empty(t, d.Actions, "nothing is drained under the used approval")
	assert.Equal(t, ReasonApprovalUsed, cond(t, d, v1alpha1.ConditionApprovalRequired).Reason)

	// A new ID approves this run.
	in.Status = d.Status
	in.ApprovalID = "after-drift"
	in.Now = in.Now.Add(time.Minute)
	d = Decide(in)
	assert.Equal(t, acts(act(ActionCordon, "w1"), act(ActionDrainStep, "w1")), d.Actions)
	assert.Equal(t, "after-drift", d.Status.Rollout.Approval.ID)
	assert.NotEqual(t, claim.Run, d.Status.Rollout.Approval.Run)
}

// The status of the cluster the controller runs in is restored to a snapshot
// taken before the approval was used. The records on the nodes survive it,
// so the restarted controller does not start the run again.
func TestApprovalNotReusedAfterRestore(t *testing.T) {
	in := approvalGateInput(t)
	in.ApprovedDigest = ""
	d := Decide(in)
	require.Equal(t, awaitingAppr, node(t, d, "w1").Phase)
	snapshot := *d.Status.DeepCopy()

	in.Status, in.Now = d.Status, in.Now.Add(time.Minute)
	in.ApprovedDigest = digestA
	d = Decide(in)
	require.Equal(t, acts(act(ActionCordon, "w1"), act(ActionDrainStep, "w1")), d.Actions)
	recordClaim(t, &in, d, "w1")

	// The restore: the status goes back, the approval stays in Git, and the
	// node is no longer cordoned or drained by anything the status knows of.
	in.Status, in.Now = snapshot, in.Now.Add(time.Hour)
	obs(&in, "w1", func(o *Observation) { o.Unschedulable, o.DrainDone = false, false })
	d = Decide(in)
	assert.Equal(t, awaitingAppr, node(t, d, "w1").Phase)
	assert.Empty(t, d.Actions)
	assert.Nil(t, d.Status.Rollout.Approval)
	c := meta.FindStatusCondition(d.Status.Conditions, v1alpha1.ConditionApprovalRequired)
	require.NotNil(t, c)
	assert.Equal(t, ReasonApprovalUsed, c.Reason)

	// Repeated decisions stay put and do not repeat the event.
	in.Status, in.Now = d.Status, in.Now.Add(time.Minute)
	d = Decide(in)
	assert.Empty(t, d.Actions)
	assert.Empty(t, d.Events)
}

// A Kubernetes upgrade step uses the approval too, and claims it before its try.
func TestKubernetesStepClaimsApproval(t *testing.T) {
	in := approvalGateInput(t)
	in.Status.Rollout.KubernetesStep = v1alpha1.KubernetesStepAPIServer
	d := &decider{in: in, st: *in.Status.DeepCopy(), now: metav1.NewTime(in.Now)}
	assert.True(t, d.approved())
	g := d.claimApproval(in.Nodes["w1"])
	assert.Equal(t, gateOK, g.kind)
	require.NotNil(t, d.st.Rollout.Approval)

	obs(&in, "w1", func(o *Observation) { o.ApprovalRecords = []ApprovalRecord{{Digest: digestA, Run: "1"}} })
	d = &decider{in: in, st: *in.Status.DeepCopy(), now: metav1.NewTime(in.Now)}
	assert.False(t, d.approved())
}
