package rollout

import (
	"fmt"
	"strconv"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
)

// approved reports whether the rollout's digest is approved by an approval
// that no other run has used. An approval applies to one run of its rollout,
// decision 32.
func (d *decider) approved() bool {
	r := d.st.Rollout
	if r == nil || d.in.ApprovedDigest != r.Digest {
		return false
	}
	node, _ := d.usedElsewhere()
	return node == ""
}

// usedElsewhere returns a node whose META records a use of the approval in
// effect by a run other than this rollout's, and that record. The record is
// on the nodes rather than only in status, so a status restored from before
// the use, such as after an etcd restore of the cluster the controller runs
// in, still shows the approval as used.
func (d *decider) usedElsewhere() (string, ApprovalRecord) {
	c := d.st.Rollout.Approval
	for _, dn := range orderNodes(d.in.Desired.Nodes) {
		for _, rec := range d.in.Nodes[dn.Name].ApprovalRecords {
			if rec.Digest != d.in.ApprovedDigest || rec.ID != d.in.ApprovalID {
				continue
			}
			if c != nil && c.Digest == rec.Digest && c.ID == rec.ID && c.Run == rec.Run {
				continue
			}
			return dn.Name, rec
		}
	}
	return "", ApprovalRecord{}
}

// usedMessage says why an approval that names the rollout's digest does not
// approve it, or "".
func (d *decider) usedMessage() string {
	node, rec := d.usedElsewhere()
	if node == "" {
		return ""
	}
	return fmt.Sprintf("the approval of rollout digest %s%s was used by run %s, recorded on node %s; set a new spec.rollout.approvedReboot.id to approve this run",
		rec.Digest, idSuffix(rec.ID), rec.Run, node)
}

func idSuffix(id string) string {
	if id == "" {
		return " without an ID"
	}
	return fmt.Sprintf(" with ID %q", id)
}

// claimApproval records that this run uses the approval in effect. The gates
// call it once every other gate has passed, right before the first step the
// approval admits on the node. The controller writes the claim to the node's
// META partition before it runs any disruptive action, and stops when it
// cannot; the claim in status is what it writes.
func (d *decider) claimApproval(obs Observation) gate {
	if obs.ApprovalKeyForeign {
		return gate{kind: gatePause, reason: ReasonApprovalRecord,
			msg: "the META key the controller records approval uses in holds a value it did not write; clear it or free the key and resume"}
	}
	r := d.st.Rollout
	if c := r.Approval; c != nil && c.Digest == d.in.ApprovedDigest && c.ID == d.in.ApprovalID {
		return gate{kind: gateOK}
	}
	// The run is named after the moment of the claim, not the rollout's
	// start: a status restored from after the start but before the claim
	// must not match a record written later.
	run := strconv.FormatInt(d.now.UnixNano(), 10)
	// The controller raises the event once the use is recorded on a node.
	r.Approval = &v1alpha1.ApprovalClaim{Digest: d.in.ApprovedDigest, ID: d.in.ApprovalID, Run: run, ClaimedAt: d.now}
	return gate{kind: gateOK}
}
