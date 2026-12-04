package rollout

import (
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
)

// setConditions derives every condition Decide owns from the new status.
// SourceReady belongs to the controller and is left alone.
func (d *decider) setConditions() {
	set := func(t string, s metav1.ConditionStatus, reason, msg string) {
		// LastTransitionTime is always given, or SetStatusCondition reads the clock.
		meta.SetStatusCondition(&d.st.Conditions, metav1.Condition{
			Type:               t,
			Status:             s,
			Reason:             reason,
			Message:            truncate(msg),
			LastTransitionTime: d.now,
		})
	}
	r := d.st.Rollout
	active := d.active()

	switch {
	case d.replaced != "":
		set(v1alpha1.ConditionReady, metav1.ConditionFalse, ReasonRolloutReplaced, d.replaced)
	case active:
		set(v1alpha1.ConditionReady, metav1.ConditionFalse, string(r.Phase), r.Message)
	case len(d.diffOnlyNodes) > 0:
		set(v1alpha1.ConditionReady, metav1.ConditionFalse, ReasonDiffOnly,
			fmt.Sprintf("%d node(s) differ from Git and spec.mode is DiffOnly: %s",
				len(d.diffOnlyNodes), strings.Join(d.diffOnlyNodes, ", ")))
	case len(d.unreachable) > 0:
		set(v1alpha1.ConditionReady, metav1.ConditionUnknown, "NodesUnreachable",
			"Talos API not answering on "+strings.Join(d.unreachable, ", "))
	default:
		set(v1alpha1.ConditionReady, metav1.ConditionTrue, "Applied", d.appliedMessage())
	}

	switch {
	case active && r.Phase == v1alpha1.RolloutProgressing:
		set(v1alpha1.ConditionReconciling, metav1.ConditionTrue, string(r.Phase), r.Message)
	case active:
		set(v1alpha1.ConditionReconciling, metav1.ConditionFalse, string(r.Phase), r.Message)
	case d.replaced != "":
		set(v1alpha1.ConditionReconciling, metav1.ConditionTrue, ReasonRolloutReplaced, d.replaced)
	default:
		set(v1alpha1.ConditionReconciling, metav1.ConditionFalse, "Idle", "no rollout in progress")
	}

	if d.stall != nil {
		set(v1alpha1.ConditionStalled, metav1.ConditionTrue, d.stall.reason, d.stall.message)
	} else {
		set(v1alpha1.ConditionStalled, metav1.ConditionFalse, "NotStalled", "")
	}

	switch {
	case d.health != nil:
		set(v1alpha1.ConditionHealthy, d.health.Status, d.health.Reason, d.health.Message)
	case meta.FindStatusCondition(d.st.Conditions, v1alpha1.ConditionHealthy) == nil:
		set(v1alpha1.ConditionHealthy, metav1.ConditionUnknown, "NotEvaluated", "no health evaluation yet")
	}

	nodes, paths := d.rebootNodes()
	never := d.in.Policy.RebootPolicy == v1alpha1.RebootPolicyNever
	if len(nodes) > 0 {
		reason := "RebootPending"
		if never {
			reason = ReasonRebootDisabled
		}
		msg := "reboot needed on " + strings.Join(nodes, ", ")
		if len(paths) > 0 {
			msg += " for " + strings.Join(paths, ", ")
		}
		set(v1alpha1.ConditionRebootRequired, metav1.ConditionTrue, reason, msg)
	} else {
		set(v1alpha1.ConditionRebootRequired, metav1.ConditionFalse, "NoRebootRequired", "")
	}

	// A Kubernetes step reboots nothing, so rebootPolicy Never does not stop it.
	kube := active && d.kubeStep() != ""
	switch {
	case len(nodes) == 0 && !kube:
		set(v1alpha1.ConditionApprovalRequired, metav1.ConditionFalse, "NotRequired", "")
	case r == nil || !active:
		// A DiffOnly report: there is no rollout digest to approve yet.
		set(v1alpha1.ConditionApprovalRequired, metav1.ConditionFalse, ReasonDiffOnly,
			"a reboot would need an approval once the set is in Reconcile mode")
	case never && !kube:
		set(v1alpha1.ConditionApprovalRequired, metav1.ConditionFalse, ReasonRebootDisabled,
			"approval has no effect while rebootPolicy is Never")
	case d.in.ApprovedDigest == r.Digest && d.usedMessage() != "":
		set(v1alpha1.ConditionApprovalRequired, metav1.ConditionTrue, ReasonApprovalUsed, d.usedMessage())
	case d.in.ApprovedDigest != r.Digest:
		var what []string
		if kube {
			what = append(what, "upgrade Kubernetes")
		}
		if len(nodes) > 0 && !never {
			what = append(what, "reboot "+strings.Join(nodes, ", "))
		}
		// The digest comes first so truncation never cuts it: operators copy it.
		set(v1alpha1.ConditionApprovalRequired, metav1.ConditionTrue, "AwaitingApproval",
			fmt.Sprintf("approve rollout digest %s in spec.rollout.approvedReboot.digest to %s",
				r.Digest, strings.Join(what, " and ")))
	default:
		set(v1alpha1.ConditionApprovalRequired, metav1.ConditionFalse, "Approved",
			fmt.Sprintf("rollout digest %s is approved", r.Digest))
	}
}

// rebootNodes lists the nodes of the active rollout, or the differing nodes
// of a DiffOnly report, that need a reboot, and the union of their reboot
// paths, at most maxRebootPaths.
func (d *decider) rebootNodes() (nodes, paths []string) {
	if !d.active() && len(d.diffOnlyNodes) == 0 {
		return nil, nil
	}
	for i := range d.st.Nodes {
		n := &d.st.Nodes[i]
		if (d.terminal(n) && n.Phase != v1alpha1.NodeOutOfSync) || !n.RebootRequired {
			continue
		}
		nodes = append(nodes, n.Name)
		for _, p := range n.RebootPaths {
			if len(paths) < maxRebootPaths && !slices.Contains(paths, p) {
				paths = append(paths, p)
			}
		}
	}
	return nodes, paths
}

func (d *decider) appliedMessage() string {
	var awaiting []string
	for _, n := range d.st.Nodes {
		if n.Phase == v1alpha1.NodeAwaitingNode {
			awaiting = append(awaiting, n.Name)
		}
	}
	msg := "all nodes run the desired configuration"
	if d.st.LastAppliedRevision != "" {
		msg = "revision " + d.st.LastAppliedRevision + " applied"
	}
	if len(awaiting) > 0 {
		msg += "; not yet installed: " + strings.Join(awaiting, ", ")
	}
	if mm := d.maintenanceNodes(); len(mm) > 0 {
		msg += "; in maintenance mode: " + strings.Join(mm, ", ")
	}
	if held := d.heldNodes(); len(held) > 0 {
		msg += "; held: " + strings.Join(held, ", ")
	}
	return msg
}
