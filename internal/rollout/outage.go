package rollout

import (
	"fmt"
	"time"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
)

// kubernetesOutageGrace is how long the target cluster's Kubernetes API may
// not answer while a node is in progress before the rollout is held. It
// covers a virtual IP moving between control planes, which Talos does
// within seconds when the node holding it reboots.
const kubernetesOutageGrace = 30 * time.Second

// Reasons a rollout is held after an outage or a change of leader.
const (
	// ReasonKubernetesAPIOutage means the target cluster's Kubernetes API
	// stopped answering while a node was in progress.
	ReasonKubernetesAPIOutage = "KubernetesAPIOutage"
	// ReasonTakeoverUnverified means a replica took over a rollout with a
	// disruptive step in flight that it cannot tell from one an outage
	// interrupted.
	ReasonTakeoverUnverified = "TakeoverUnverified"
)

// ReasonTakeoverVerified marks a replica verifying that the single control
// plane it took over mid-reboot came back at its target.
const ReasonTakeoverVerified = "TakeoverVerified"

// inProgress reports whether something has been sent to a node in this phase
// that the rollout has not finished with: a live change being tried or
// committed, or a disruptive step, and the verification after either.
func inProgress(p v1alpha1.NodePhase) bool {
	switch p {
	case v1alpha1.NodeApplying, v1alpha1.NodeCommitting, v1alpha1.NodeVerifying:
		return true
	}
	return Disruptive(p)
}

// nodeIn returns the first node whose phase matches, or nil.
func (d *decider) nodeIn(match func(v1alpha1.NodePhase) bool) *v1alpha1.NodeStatus {
	for i := range d.st.Nodes {
		if match(d.st.Nodes[i].Phase) {
			return &d.st.Nodes[i]
		}
	}
	return nil
}

// soleControlPlane reports whether the node is the only control plane of a
// cluster the controller does not run in, the one cluster whose Kubernetes
// API the controller takes down on purpose.
func (d *decider) soleControlPlane(n *v1alpha1.NodeStatus) bool {
	if !d.in.Cluster.Remote || n.Role != roleControlPlane {
		return false
	}
	count := 0
	for _, dn := range d.in.Desired.Nodes {
		if dn.Role == roleControlPlane {
			count++
		}
	}
	return count == 1
}

// expectedOutage reports whether the Kubernetes API is down because the
// rollout reboots the cluster's only control plane. Rebooting and Recovering
// fail the node at their own timeouts, which bounds the outage.
func (d *decider) expectedOutage(n *v1alpha1.NodeStatus) bool {
	return d.soleControlPlane(n) && (n.Phase == v1alpha1.NodeRebooting || n.Phase == v1alpha1.NodeRecovering)
}

// kubernetesOutage records an outage of the target cluster's Kubernetes API
// while a node is in progress, and holds the rollout once it lasted the grace
// period, whether the API is still down or answers again. It reports true
// when the rollout is held.
func (d *decider) kubernetesOutage() bool {
	r := d.st.Rollout
	since := r.KubernetesAPIUnavailableSince
	n := d.nodeIn(inProgress)
	if !d.in.Cluster.KubernetesAPIDown {
		r.KubernetesAPIUnavailableSince = nil
		if since == nil || d.since(since) < kubernetesOutageGrace {
			return false
		}
		d.hold(ReasonKubernetesAPIOutage, fmt.Sprintf(
			"the cluster's Kubernetes API stopped answering at %s during the rollout and answers again; check the cluster and every node, then resume",
			since.UTC().Format(time.RFC3339)))
		return true
	}
	if n == nil || d.expectedOutage(n) {
		r.KubernetesAPIUnavailableSince = nil
		return false
	}
	if since == nil {
		r.KubernetesAPIUnavailableSince = d.nowPtr()
		return false
	}
	if d.since(since) < kubernetesOutageGrace {
		return false
	}
	d.hold(ReasonKubernetesAPIOutage, fmt.Sprintf(
		"the cluster's Kubernetes API has not answered since %s while node %s was %s; check the cluster and the node, then resume",
		since.UTC().Format(time.RFC3339), n.Name, n.Phase))
	return true
}

// adopt settles a rollout this process decides for the first time. A
// disruptive step in flight was started by another process, which may have
// been stopped by an outage the controller could not record, so the rollout
// is held unless this process verifies one of two cases: the previous leader
// handed over to it, or the cluster's only control plane rebooted as
// expected and came back at its target. It reports true when nothing else
// may happen in this decision.
func (d *decider) adopt() bool {
	if !d.in.Replica.Adopting || d.adopted {
		return false
	}
	d.adopted = true
	if h := d.st.Rollout.Handover; h != nil && h.AcceptedBy != "" && h.AcceptedBy == d.in.Replica.Identity {
		return false
	}
	n := d.nodeIn(Disruptive)
	if n == nil {
		return false
	}
	if d.soleControlPlane(n) && (n.Phase == v1alpha1.NodeRebooting || n.Phase == v1alpha1.NodeRecovering) {
		switch {
		case d.backAtTarget(n):
			d.event(false, ReasonTakeoverVerified, fmt.Sprintf(
				"took over the rollout while node %s, the only control plane, was %s; it is back at its target", n.Name, n.Phase))
			return false
		case !d.rebooted(n) && d.withinPhaseTimeout(n):
			d.adopted = false
			r := d.st.Rollout
			r.Phase = v1alpha1.RolloutProgressing
			r.CurrentNode = n.Name
			r.Message = truncate(fmt.Sprintf("%s: took over while the only control plane was %s; waiting for it to come back at its target", n.Name, n.Phase))
			d.requeue = requeueFast
			return true
		}
	}
	d.hold(ReasonTakeoverUnverified, fmt.Sprintf(
		"this replica took over the rollout while node %s was %s and cannot tell whether an outage interrupted that step; check the node and resume",
		n.Name, n.Phase))
	return true
}

// backAtTarget reports whether a rebooted node runs a new boot with the
// desired configuration in both slots and the desired Talos version.
func (d *decider) backAtTarget(n *v1alpha1.NodeStatus) bool {
	if !d.rebooted(n) {
		return false
	}
	obs := d.in.Nodes[n.Name]
	if !obs.InSync || !obs.PersistedInSync {
		return false
	}
	want := d.desiredNode(n.Name).TalosVersion
	return want == "" || obs.TalosVersion == want
}

// rebooted reports whether the node answers with another boot than the one
// recorded before its reboot.
func (d *decider) rebooted(n *v1alpha1.NodeStatus) bool {
	obs, ok := d.reachable(n)
	return ok && obs.BootID != "" && obs.BootID != n.BootID
}

func (d *decider) withinPhaseTimeout(n *v1alpha1.NodeStatus) bool {
	limit := d.t.healthTimeout
	if n.Phase == v1alpha1.NodeRebooting {
		limit = d.t.rebootTimeout
	}
	return d.since(n.PhaseStartTime) < limit
}
