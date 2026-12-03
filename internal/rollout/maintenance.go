package rollout

import (
	"fmt"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
)

// ReasonNodeMaintenance is the event of a node found in Talos maintenance mode.
const ReasonNodeMaintenance = "NodeInMaintenance"

const msgMaintenance = "Talos maintenance mode: the node has no machine configuration; the controller sends it nothing until it is installed"

func (d *decider) inMaintenance(n *v1alpha1.NodeStatus) bool {
	obs, ok := d.in.Nodes[n.Name]
	return ok && obs.Maintenance
}

// toMaintenance takes a node out of the rollout. A node that had been seen
// running and now waits for a configuration has lost its STATE partition or
// been reset, which is worth a warning; a node not yet installed is not.
func (d *decider) toMaintenance(n *v1alpha1.NodeStatus) {
	from := n.Phase
	if d.setPhase(n, v1alpha1.NodeMaintenance) && from != "" && from != v1alpha1.NodeAwaitingNode {
		d.event(true, ReasonNodeMaintenance, fmt.Sprintf("node %s is in Talos maintenance mode, without a machine configuration; it was %s", n.Name, from))
	}
	msg := msgMaintenance
	if n.CordonedByController {
		msg += "; the controller cordoned it and it stays cordoned"
	}
	d.setMessage(n, msg)
}

// refreshMaintenance takes nodes found in maintenance mode out of the active
// rollout. A node that has not started a change, or has finished one, simply
// leaves it. A node in the middle of one fails: its configuration is gone
// under the controller, and the operator has to look at it before anything
// else moves.
func (d *decider) refreshMaintenance() {
	for i := range d.st.Nodes {
		n := &d.st.Nodes[i]
		if !d.inMaintenance(n) {
			continue
		}
		switch {
		case n.Phase == v1alpha1.NodeMaintenance || n.Phase == v1alpha1.NodeFailed:
		case n.Phase == "", n.Phase == v1alpha1.NodeInSync, n.Phase == v1alpha1.NodeAwaitingNode, mayHold(n):
			d.toMaintenance(n)
		default:
			d.fail(n, fmt.Sprintf("the node went into Talos maintenance mode, without a machine configuration, while %s; the controller sends it nothing", n.Phase))
		}
	}
}

// maintenanceNodes lists the nodes in phase Maintenance.
func (d *decider) maintenanceNodes() []string {
	var out []string
	for _, n := range d.st.Nodes {
		if n.Phase == v1alpha1.NodeMaintenance {
			out = append(out, n.Name)
		}
	}
	return out
}
