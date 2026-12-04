package rollout

import (
	"fmt"
	"strings"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
)

// replaceableReasons are the pauses a newer revision may lift by replacing
// the rollout, decision 34. Each is raised in Preflight, before anything is
// sent to the node but a dry run or an installer pull, and each says the
// revision itself is what the controller refuses, so waiting for it cannot
// help and only a new revision or a resume after a fix can.
var replaceableReasons = map[string]bool{
	ReasonDryRunRejected:         true,
	ReasonKubernetesDowngrade:    true,
	ReasonTalosDowngrade:         true,
	ReasonUnsupportedVersionStep: true,
	ReasonUnsupportedKubernetes:  true,
	ReasonKubernetesVersionSkip:  true,
	ReasonKubernetesWithTalos:    true,
	ReasonInstallerNotPinned:     true,
	ReasonIntermediateConfig:     true,
}

// replaceIfPaused ends a paused rollout in favour of the newer revision the
// controller passed, when the pause is one a new revision may fix and no node
// is in the middle of a change. The next decision starts the new rollout from
// the source, like any rollout.
func (d *decider) replaceIfPaused() {
	r := d.st.Rollout
	newer := d.in.Newer
	if r == nil || r.Phase != v1alpha1.RolloutPaused || d.stall == nil || !replaceableReasons[d.stall.reason] ||
		newer.Digest == "" || newer.Digest == r.Digest {
		return
	}
	for i := range d.st.Nodes {
		if why := d.midChange(&d.st.Nodes[i]); why != "" {
			r.Message = truncate(fmt.Sprintf("%s; revision %s waits, since node %s %s", r.Message, newer.Revision, d.st.Nodes[i].Name, why))
			return
		}
	}
	msg := fmt.Sprintf("revision %s replaces the rollout of %s, which paused with %s: %s",
		newer.Revision, r.Revision, d.stall.reason, d.stall.message)
	for i := range d.st.Nodes {
		n := &d.st.Nodes[i]
		if n.Phase == v1alpha1.NodePaused || n.Phase == v1alpha1.NodePreflight || n.Phase == v1alpha1.NodeAwaitingApproval {
			d.setPhase(n, v1alpha1.NodePending)
			d.setMessage(n, "waiting for the rollout of revision "+newer.Revision)
		}
	}
	d.st.Rollout = nil
	d.stall = nil
	d.replaced = truncate(msg)
	d.action(ActionUnpin, "")
	if d.in.Cluster.HoldsLease {
		d.action(ActionReleaseLease, "")
	}
	d.event(false, ReasonRolloutReplaced, msg)
	d.requeue = requeueFast
}

// midChange returns why a node is in the middle of a change, or "": tried,
// staged, drained, upgraded or rebooted and not back to a committed state, or
// with a Talos call still running for it. A rollout with such a node is never
// replaced, since the new one would start from a state no decision of it
// checked.
func (d *decider) midChange(n *v1alpha1.NodeStatus) string {
	if ops := d.in.InFlight[n.Name]; len(ops) > 0 {
		names := make([]string, len(ops))
		for i, op := range ops {
			names[i] = string(op)
		}
		return "has " + strings.Join(names, ", ") + " in flight"
	}
	switch n.Phase {
	case "", v1alpha1.NodePending, v1alpha1.NodePreflight, v1alpha1.NodeAwaitingApproval, v1alpha1.NodePaused,
		v1alpha1.NodeInSync, v1alpha1.NodeOutOfSync, v1alpha1.NodeAwaitingNode, v1alpha1.NodeHeld, v1alpha1.NodeMaintenance,
		v1alpha1.NodeCompleted:
	default:
		return "is " + string(n.Phase)
	}
	var why []string
	if n.Try != nil {
		why = append(why, "has a try in flight")
	}
	if n.BootID != "" || n.RebootCount > 0 {
		why = append(why, "has a reboot recorded")
	}
	if n.CordonedByController {
		why = append(why, "was cordoned by the controller")
	}
	if u := n.Upgrade; u != nil && (u.Installed || u.Done) {
		why = append(why, "had Talos "+u.To+" installed")
	}
	if la := n.LastAction; la != nil && la.Type != string(ActionDryRun) {
		why = append(why, "was sent "+la.Type)
	}
	return strings.Join(why, ", ")
}
