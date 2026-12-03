package rollout

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
)

const (
	// defaultLeaderLease is controller-runtime's leader-election lease
	// duration, for a caller that passes none.
	defaultLeaderLease = 15 * time.Second
	// handoverLeases is the handover deadline in leader-election leases.
	handoverLeases = 3
	// maxSuccessors bounds Handover.Successors, as the CRD does.
	maxSuccessors = 8
)

// Disruptive reports whether a node in this phase is being disrupted: drained,
// staged for a reboot, upgraded, rebooted, or coming back from a reboot.
func Disruptive(p v1alpha1.NodePhase) bool {
	switch p {
	case v1alpha1.NodeDraining, v1alpha1.NodeStaging, v1alpha1.NodeUpgrading, v1alpha1.NodeRebooting, v1alpha1.NodeRecovering:
		return true
	}
	return false
}

// ownNode reports whether the node is the one the controller runs on.
func (d *decider) ownNode(n *v1alpha1.NodeStatus) bool {
	c := d.in.Cluster.ControllerNode
	return c != "" && n.Name == c
}

// ownNodeGate is the gate for the node the controller runs on, checked
// before any other reboot gate. The node is never drained by the replica on
// it, and only Preflight may hand it over to another replica: once a drain
// has started, the replica on the node must not be there.
func (d *decider) ownNodeGate(n *v1alpha1.NodeStatus, handover bool) (gate, bool) {
	if !d.ownNode(n) {
		return gate{}, false
	}
	if !handover {
		return gate{kind: gatePause, reason: ReasonControllerNode,
			msg: "the controller runs on this node and never reboots the node it runs on; move it and resume"}, true
	}
	if len(d.in.Replica.Standbys) == 0 {
		return gate{kind: gatePause, reason: ReasonControllerNode,
			msg: "the controller never reboots the node it runs on, and no other replica of the controller runs on another node to take it over; the rollout continues once one does"}, true
	}
	return gate{}, false
}

// handoverGate is the last gate for the node the controller runs on, once
// every other gate passed: hand the rollout over, or wait until no other
// set is mid-disruption.
func (d *decider) handoverGate(n *v1alpha1.NodeStatus) (gate, bool) {
	if !d.ownNode(n) {
		return gate{}, false
	}
	if busy := d.in.Replica.Busy; len(busy) > 0 {
		return gate{kind: gateWait, msg: "waiting to hand over to another replica until the disruptive steps of " +
			strings.Join(busy, ", ") + " finish"}, true
	}
	// Giving up leadership ends the process and cancels its Talos calls.
	if nodes := slices.Sorted(maps.Keys(d.in.InFlight)); len(nodes) > 0 {
		return gate{kind: gateWait, msg: "waiting to hand over to another replica until the Talos calls in flight for " +
			strings.Join(nodes, ", ") + " return"}, true
	}
	return gate{kind: gateHandover}, true
}

// handOver records the handover and gives up leadership. The node stays in
// Preflight; the successor runs its gates again before draining it.
func (d *decider) handOver(n *v1alpha1.NodeStatus) bool {
	r := d.st.Rollout
	rep := d.in.Replica
	lease := rep.LeaseDuration
	if lease <= 0 {
		lease = defaultLeaderLease
	}
	successors := slices.Sorted(slices.Values(rep.Standbys))
	successors = successors[:min(len(successors), maxSuccessors)]
	r.Handover = &v1alpha1.Handover{
		Digest:     r.Digest,
		Node:       n.Name,
		Leader:     rep.Identity,
		Successors: successors,
		RecordedAt: d.now,
		Deadline:   metav1.NewTime(d.now.Add(handoverLeases * lease)),
	}
	d.action(ActionHandOver, "")
	d.event(false, ReasonHandingOver, fmt.Sprintf("replica %s hands the rollout over to %s before node %s, which it runs on, is drained",
		rep.Identity, strings.Join(successors, ", "), n.Name))
	return d.waitPreflight(n, msgHandingOver)
}

const msgHandingOver = "handing the rollout over to another replica of the controller before draining the node it runs on"

// settleHandover deals with a recorded handover before any node moves. It
// reports true when nothing else may happen in this decision.
//
// The replica that recorded it gives up leadership again, since it should
// not be leading any more. Another replica continues only when it was one of
// the successors the record names, which proves its process was already
// running when the record was written, and it took leadership before the
// deadline. Otherwise the handover may be one an outage interrupted and
// outlived, so the rollout is held.
func (d *decider) settleHandover() bool {
	r := d.st.Rollout
	h := r.Handover
	if h == nil {
		return false
	}
	if h.Digest != r.Digest {
		r.Handover = nil
		return false
	}
	if h.AcceptedBy != "" {
		// The node is upgraded once; after that the record has done its job.
		if n := d.statusNode(h.Node); n == nil || n.Phase == v1alpha1.NodeCompleted || d.terminal(n) {
			r.Handover = nil
		}
		return false
	}
	rep := d.in.Replica
	if rep.Identity != "" && rep.Identity == h.Leader {
		d.action(ActionHandOver, "")
		r.Phase = v1alpha1.RolloutProgressing
		r.CurrentNode = h.Node
		r.Message = truncate(h.Node + ": " + msgHandingOver)
		d.requeue = requeueFast
		return true
	}
	if why := handoverUnverified(h, rep); why != "" {
		d.hold(ReasonHandoverUnverified, fmt.Sprintf(
			"replica %s handed the rollout over before draining node %s, and %s; it cannot tell a clean handover from one an outage interrupted, so check the node and resume",
			h.Leader, h.Node, why))
		return true
	}
	h.AcceptedBy = rep.Identity
	d.event(false, ReasonHandoverAccepted, fmt.Sprintf("replica %s took over the rollout from %s and continues with node %s",
		rep.Identity, h.Leader, h.Node))
	return false
}

// handoverUnverified says why this replica may not continue a handover, or "".
func handoverUnverified(h *v1alpha1.Handover, rep Replica) string {
	switch {
	case rep.Identity == "" || !slices.Contains(h.Successors, rep.Identity):
		return "this replica was not running when the handover was recorded"
	case rep.LeadingSince.IsZero():
		return "this replica does not know when it took leadership"
	case !rep.LeadingSince.Before(h.Deadline.Time):
		return fmt.Sprintf("this replica took leadership at %s, after the handover deadline %s",
			rep.LeadingSince.UTC().Format(time.RFC3339), h.Deadline.UTC().Format(time.RFC3339))
	}
	return ""
}

// statusNode returns the node's status, or nil.
func (d *decider) statusNode(name string) *v1alpha1.NodeStatus {
	for i := range d.st.Nodes {
		if d.st.Nodes[i].Name == name {
			return &d.st.Nodes[i]
		}
	}
	return nil
}
