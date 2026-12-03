package rollout

import (
	"fmt"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
)

// Event reasons of a node hold.
const (
	ReasonNodeHeld     = "NodeHeld"
	ReasonNodeReleased = "NodeReleased"
)

// heldBy returns where an operator set the node's hold, or "".
func (d *decider) heldBy(n *v1alpha1.NodeStatus) string {
	return d.in.Held[n.Name]
}

// mayHold reports whether a node can leave the rollout now. A node with a try
// in flight or a reboot recorded finishes that step first: leaving it there
// would strand a try that reverts on its own timer, or a reboot the
// controller can no longer recover.
func mayHold(n *v1alpha1.NodeStatus) bool {
	switch n.Phase {
	case v1alpha1.NodePending, v1alpha1.NodeOutOfSync, v1alpha1.NodePreflight,
		v1alpha1.NodeAwaitingApproval, v1alpha1.NodePaused, v1alpha1.NodeHeld:
		return n.Try == nil && n.BootID == ""
	}
	return false
}

// holdNode moves a node out of the rollout and reports what it is held from.
func (d *decider) holdNode(n *v1alpha1.NodeStatus, obs Observation, reachable bool) {
	if d.setPhase(n, v1alpha1.NodeHeld) {
		d.event(false, ReasonNodeHeld, fmt.Sprintf("node %s is held by %s and left out of rollouts", n.Name, d.heldBy(n)))
	}
	msg := "held by " + d.heldBy(n)
	switch {
	case !reachable:
		msg += "; Talos API not answering"
	case !obs.InSync || !obs.PersistedInSync:
		d.updateDiff(n, obs)
		msg += fmt.Sprintf("; %d path(s) differ and wait for the hold to be removed", n.ChangeCount)
	}
	if n.CordonedByController {
		msg += "; the controller cordoned it and it stays cordoned"
	}
	d.setMessage(n, msg)
}

// refreshHolds moves held nodes out of the active rollout and returns
// released ones to it. A held node is terminal for the rollout, so it is
// never the node in progress and the next node starts without it.
func (d *decider) refreshHolds() {
	for i := range d.st.Nodes {
		n := &d.st.Nodes[i]
		held := d.heldBy(n) != ""
		switch {
		case held && mayHold(n):
			obs, reachable := d.reachable(n)
			d.holdNode(n, obs, reachable)
		case !held && n.Phase == v1alpha1.NodeHeld:
			d.setPhase(n, v1alpha1.NodePending)
			d.setMessage(n, "")
			d.event(false, ReasonNodeReleased, fmt.Sprintf("the hold on node %s was removed; it rejoins the rollout", n.Name))
		}
	}
}

// heldNodes lists the nodes in phase Held.
func (d *decider) heldNodes() []string {
	var out []string
	for _, n := range d.st.Nodes {
		if n.Phase == v1alpha1.NodeHeld {
			out = append(out, n.Name)
		}
	}
	return out
}
