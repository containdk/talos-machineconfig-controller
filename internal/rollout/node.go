package rollout

import (
	"fmt"
	"slices"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
)

// advance moves one node through as many transitions as the observations
// allow. It stops after the first transition that emits actions, because a
// later transition must not run unless those actions succeeded. It reports
// whether the node finished and the next node may start in this decision.
func (d *decider) advance(n *v1alpha1.NodeStatus) bool {
	if n.PhaseStartTime == nil {
		n.PhaseStartTime = d.nowPtr()
	}
	for range maxSteps {
		before, phase := len(d.actions), n.Phase
		cont := d.step(n)
		if len(d.actions) > before || !cont {
			return false
		}
		if d.terminal(n) {
			return true
		}
		if n.Phase == phase {
			return false
		}
	}
	return false
}

// step runs one transition. It returns true when the node changed phase
// without actions and should be evaluated again.
func (d *decider) step(n *v1alpha1.NodeStatus) bool {
	switch n.Phase {
	case v1alpha1.NodePending:
		d.setPhase(n, v1alpha1.NodePreflight)
		return true
	case v1alpha1.NodePreflight, v1alpha1.NodeAwaitingApproval, v1alpha1.NodePaused:
		// Approval and pauses are gates, re-evaluated every decision, so an
		// approval or a fixed cause lets the node continue. Failed is not.
		return d.preflight(n)
	case v1alpha1.NodeApplying:
		return d.applying(n)
	case v1alpha1.NodeDraining:
		return d.draining(n)
	case v1alpha1.NodeStaging, v1alpha1.NodeRebooting:
		// Decide never persists Staging. Should it appear, a reboot may have
		// been requested, so it is treated as Rebooting and never re-issued.
		return d.rebooting(n)
	case v1alpha1.NodeRecovering:
		return d.recovering(n)
	case v1alpha1.NodeVerifying:
		return d.verifying(n)
	case v1alpha1.NodeCompleted:
		return d.uncordon(n)
	case v1alpha1.NodeFailed:
		d.stall = &stall{reason: ReasonNodeFailed, message: n.Name + ": " + n.Message}
		d.requeue = 0
		return false
	default:
		return d.fail(n, fmt.Sprintf("unknown phase %q in status", n.Phase))
	}
}

func (d *decider) preflight(n *v1alpha1.NodeStatus) bool {
	obs, ok := d.reachable(n)
	if !ok {
		return d.waitPreflight(n, "waiting for the Talos API to answer")
	}
	if obs.InSync {
		// Applied by someone else, such as an operator rebooting a single
		// control plane by hand. It is verified like any other node.
		d.toVerifying(n)
		return true
	}
	d.updateRebootInfo(n, obs)
	if obs.NeedsReboot {
		g := d.rebootGates(n, obs)
		switch g.kind {
		case gateOK:
			return d.toDraining(n, obs)
		case gateApproval:
			return d.awaitApproval(n)
		case gatePause:
			return d.pause(n, g.reason, g.msg)
		case gateLease:
			d.action(ActionAcquireLease, "")
			return d.waitPreflight(n, g.msg)
		default:
			return d.waitPreflight(n, g.msg)
		}
	}
	if msg := d.commonGates(n, obs, false); msg != "" {
		return d.waitPreflight(n, msg)
	}
	return d.toApplying(n)
}

func (d *decider) waitPreflight(n *v1alpha1.NodeStatus, msg string) bool {
	d.setPhase(n, v1alpha1.NodePreflight)
	d.setMessage(n, msg)
	d.requeue = requeueSlow
	return false
}

func (d *decider) toApplying(n *v1alpha1.NodeStatus) bool {
	d.setPhase(n, v1alpha1.NodeApplying)
	d.setMessage(n, "applying the configuration without a reboot")
	d.issue(n, ActionApplyNoReboot)
	d.requeue = requeueFast
	return false
}

// issue records the action as the node's LastAction before emitting it, so the
// intent is persisted with the status even if the process dies before it runs.
func (d *decider) issue(n *v1alpha1.NodeStatus, t ActionType) {
	attempt := int32(1)
	if n.LastAction != nil && n.LastAction.Type == string(t) {
		attempt = n.LastAction.Attempt + 1
	}
	n.LastAction = &v1alpha1.NodeAction{Type: string(t), Attempt: attempt, IssuedAt: *d.nowPtr()}
	if t == ActionReboot {
		d.action(ActionApplyStaged, n.Name)
	}
	d.action(t, n.Name)
}

// applying waits for a live apply to take effect. A live apply is idempotent,
// so when the node is not in sync it is issued again: the earlier attempt
// failed, or the process stopped between persisting the intent and running it.
func (d *decider) applying(n *v1alpha1.NodeStatus) bool {
	obs, ok := d.reachable(n)
	if ok && obs.InSync {
		n.AppliedDigest = n.DesiredDigest
		d.toVerifying(n)
		return true
	}
	if d.since(n.PhaseStartTime) >= d.t.healthTimeout {
		return d.fail(n, fmt.Sprintf("configuration not active %s after the live apply", d.t.healthTimeout))
	}
	last := n.LastAction
	if last == nil || last.Type != string(ActionApplyNoReboot) {
		// Status from before LastAction existed, or a lost record: issue afresh.
		d.issue(n, ActionApplyNoReboot)
		d.setMessage(n, "applying the configuration without a reboot")
		d.requeue = requeueFast
		return false
	}
	if ok && d.since(&last.IssuedAt) >= applyRetryDelay {
		if last.Attempt >= maxApplyAttempts {
			msg := fmt.Sprintf("configuration not active after %d live apply attempts", last.Attempt)
			if last.Error != "" {
				msg += ": " + last.Error
			}
			return d.fail(n, msg)
		}
		d.issue(n, ActionApplyNoReboot)
		d.setMessage(n, fmt.Sprintf("applying again, attempt %d of %d", last.Attempt+1, maxApplyAttempts))
		d.requeue = requeueFast
		return false
	}
	d.setMessage(n, "waiting for the applied configuration to become active")
	d.requeue = requeueFast
	return false
}

func (d *decider) toDraining(n *v1alpha1.NodeStatus, obs Observation) bool {
	d.setPhase(n, v1alpha1.NodeDraining)
	// Kept true across a resume: the controller cordoned it in an earlier pass.
	n.CordonedByController = n.CordonedByController || !obs.Unschedulable
	if !obs.Unschedulable {
		d.action(ActionCordon, n.Name)
	}
	d.action(ActionDrainStep, n.Name)
	d.event(false, ReasonNodeDraining, fmt.Sprintf("draining node %s for a reboot", n.Name))
	d.setMessage(n, "draining")
	d.requeue = requeueFast
	return false
}

// draining drains the node, then checks every reboot gate again before
// staging and rebooting, since time has passed since Preflight.
func (d *decider) draining(n *v1alpha1.NodeStatus) bool {
	obs, seen := d.in.Nodes[n.Name]
	timedOut := d.since(n.PhaseStartTime) >= d.t.drainTimeout
	switch {
	case !seen:
		if timedOut {
			return d.fail(n, fmt.Sprintf("drain did not finish within %s: node not observed", d.t.drainTimeout))
		}
		d.setMessage(n, "draining: node not observed")
		d.requeue = requeueFast
		return false
	case !obs.Unschedulable:
		// The cordon failed or someone uncordoned the node. Draining an
		// uncordoned node lets evicted pods land on it again.
		if timedOut {
			return d.fail(n, fmt.Sprintf("drain did not finish within %s: node is not cordoned", d.t.drainTimeout))
		}
		d.action(ActionCordon, n.Name)
		d.action(ActionDrainStep, n.Name)
		d.setMessage(n, "draining: cordoning again")
		d.requeue = requeueFast
		return false
	case !obs.DrainDone:
		blocked := ""
		if len(obs.DrainMigrating) > 0 {
			blocked += "; migrating " + strings.Join(obs.DrainMigrating, ", ")
		}
		if len(obs.DrainBlockedBy) > 0 {
			blocked += "; blocked by " + strings.Join(obs.DrainBlockedBy, ", ")
		}
		if len(obs.DrainAttachedVolumes) > 0 {
			blocked += "; waiting for volumes to detach: " + strings.Join(obs.DrainAttachedVolumes, ", ")
		}
		if timedOut {
			return d.fail(n, fmt.Sprintf("drain did not finish within %s%s", d.t.drainTimeout, blocked))
		}
		d.action(ActionDrainStep, n.Name)
		d.setMessage(n, "draining"+blocked)
		d.requeue = requeueFast
		return false
	}

	waitDrained := func(msg string) bool {
		if timedOut {
			return d.fail(n, fmt.Sprintf("drained but not rebooted within the drain timeout %s: %s", d.t.drainTimeout, msg))
		}
		d.setMessage(n, "drained; "+msg)
		d.requeue = requeueSlow
		return false
	}
	if !obs.TalosReachable {
		return waitDrained("waiting for the Talos API to answer")
	}
	g := d.rebootGates(n, obs)
	switch g.kind {
	case gateApproval:
		return d.awaitApproval(n)
	case gatePause:
		return d.pause(n, g.reason, g.msg)
	case gateLease:
		d.action(ActionAcquireLease, "")
		return waitDrained(g.msg)
	case gateWait:
		return waitDrained(g.msg)
	}
	if obs.BootID == "" {
		// Without the boot ID the controller cannot tell that the node rebooted.
		return waitDrained("waiting for the node's boot ID before rebooting")
	}

	// Staging: record the boot ID, then stage and reboot in one decision. The
	// status, including the intent in LastAction, is persisted before the
	// actions run; rebooting decides from observation whether they happened.
	n.BootID = obs.BootID
	// A node back here from an unacknowledged reboot carries that attempt.
	last := n.LastAction
	d.setPhase(n, v1alpha1.NodeRebooting)
	n.LastAction = last
	d.issue(n, ActionReboot)
	d.event(false, ReasonNodeRebooting, fmt.Sprintf("staged the configuration on node %s and rebooted it", n.Name))
	d.setMessage(n, "rebooting")
	d.requeue = requeueFast
	return false
}

func (d *decider) rebooting(n *v1alpha1.NodeStatus) bool {
	if n.BootID == "" {
		return d.fail(n, "no boot ID was recorded before the reboot, so the controller cannot tell whether the node rebooted")
	}
	obs, ok := d.reachable(n)
	if ok && obs.BootID != "" && obs.BootID != n.BootID {
		d.setPhase(n, v1alpha1.NodeRecovering)
		d.setMessage(n, "back after the reboot")
		return true
	}
	if d.mayReissueReboot(n, obs, ok) {
		// Back through Draining rather than rebooting from here: the drain,
		// volume detachment, approval, lease, budget, etcd quorum and controller
		// node checks may all have changed since the first reboot passed them.
		// The record of the first attempt is kept, so the attempt cap holds.
		last := n.LastAction
		d.event(true, ReasonRebootReissued, fmt.Sprintf(
			"node %s still runs its pre-reboot boot and Talos never accepted the reboot; draining and checking every gate before rebooting again", n.Name))
		d.toDraining(n, obs)
		n.LastAction = last
		d.setMessage(n, "the reboot never reached the node; draining and checking every gate before rebooting again")
		return false
	}
	if d.since(n.PhaseStartTime) >= d.t.rebootTimeout {
		if ok && obs.BootID == n.BootID {
			return d.fail(n, fmt.Sprintf("node did not reboot within %s: boot ID unchanged, so the staged apply or the reboot failed",
				d.t.rebootTimeout))
		}
		return d.fail(n, fmt.Sprintf("node did not come back within %s after the reboot", d.t.rebootTimeout))
	}
	d.setMessage(n, "waiting for the node to come back after the reboot")
	d.requeue = requeueFast
	return false
}

// mayReissueReboot allows a second stage-and-reboot only when every signal says
// the first one never reached the node: Talos did not acknowledge it, the node
// still runs the boot recorded before it, it is running and healthy rather than
// shutting down, and long enough has passed for a reboot in flight to have shown.
// A reboot Talos acknowledged is never issued again.
func (d *decider) mayReissueReboot(n *v1alpha1.NodeStatus, obs Observation, reachable bool) bool {
	last := n.LastAction
	if last == nil || last.Type != string(ActionReboot) || last.Acknowledged || last.Attempt >= maxRebootAttempts {
		return false
	}
	if !reachable || !obs.TalosHealthy || obs.BootID == "" || obs.BootID != n.BootID {
		return false
	}
	return d.since(&last.IssuedAt) >= rebootRetryDelay
}

// recovering waits for the rebooted node to run the staged configuration.
func (d *decider) recovering(n *v1alpha1.NodeStatus) bool {
	obs, ok := d.reachable(n)
	if ok && obs.InSync && obs.TalosHealthy && obs.KubeReady {
		n.AppliedDigest = n.DesiredDigest
		d.toVerifying(n)
		return true
	}
	// Only judged once Talos is healthy: during boot apid answers before the
	// machine stage is running.
	if ok && obs.TalosHealthy && !obs.InSync {
		return d.fail(n, "node rebooted but the staged configuration is not active; it booted with a different configuration")
	}
	why := "Talos API not answering"
	switch {
	case !ok:
	case !obs.TalosHealthy:
		why = "Talos services not healthy"
	case !obs.KubeReady:
		why = "Kubernetes node not Ready"
	}
	if d.since(n.PhaseStartTime) >= d.t.healthTimeout {
		return d.fail(n, fmt.Sprintf("node not ready within %s after the reboot: %s", d.t.healthTimeout, why))
	}
	d.setMessage(n, "recovering after the reboot: "+why)
	d.requeue = requeueFast
	return false
}

func (d *decider) toVerifying(n *v1alpha1.NodeStatus) {
	d.setPhase(n, v1alpha1.NodeVerifying)
	d.setMessage(n, "verifying health")
}

// verifying holds the node healthy for the stabilisation period. A node that
// needed a reboot uses the reboot period, however it got here.
func (d *decider) verifying(n *v1alpha1.NodeStatus) bool {
	obs, seen := d.in.Nodes[n.Name]
	why := d.unhealthy(n, obs, seen)
	if why != "" {
		d.recordHealth(metav1.ConditionFalse, "NodeUnhealthy", n.Name+": "+why)
		n.HealthySince = nil
		if d.since(n.PhaseStartTime) >= d.t.healthTimeout {
			return d.fail(n, fmt.Sprintf("not healthy within %s: %s", d.t.healthTimeout, why))
		}
		d.setMessage(n, "waiting for health: "+why)
		d.requeue = requeueSlow
		return false
	}
	d.recordHealth(metav1.ConditionTrue, "NodeHealthy", n.Name+" is healthy")
	if n.HealthySince == nil {
		n.HealthySince = d.nowPtr()
	}
	period := d.t.stabilization
	if n.RebootRequired {
		period = d.t.rebootStabilize
	}
	if d.since(n.HealthySince) >= period {
		return d.complete(n)
	}
	d.setMessage(n, fmt.Sprintf("healthy, stabilising for %s", period))
	d.requeue = requeueSlow
	return false
}

func (d *decider) unhealthy(n *v1alpha1.NodeStatus, obs Observation, seen bool) string {
	switch {
	case !seen || !obs.TalosReachable:
		return "Talos API not answering"
	case !obs.InSync:
		return "active configuration differs from the desired one"
	case !obs.TalosHealthy:
		return "Talos services not healthy"
	case !obs.KubeReady:
		return "Kubernetes node not Ready"
	case !d.in.Cluster.ChecksPassing:
		return "health checks failing: " + d.in.Cluster.ChecksMessage
	case isControlPlane(n, obs) && !obs.EtcdHealthy:
		return "etcd member not healthy"
	}
	return ""
}

func (d *decider) complete(n *v1alpha1.NodeStatus) bool {
	d.setPhase(n, v1alpha1.NodeCompleted)
	n.AppliedDigest = n.DesiredDigest
	n.RebootRequired = false
	n.RebootPaths = nil
	n.BootID = ""
	n.Message = ""
	d.event(false, ReasonNodeCompleted, fmt.Sprintf("node %s runs the configuration of revision %s", n.Name, d.st.Rollout.Revision))
	if n.CordonedByController {
		// CordonedByController stays true until an observation shows the node
		// schedulable, so a failed uncordon is retried and never forgotten.
		d.action(ActionUncordon, n.Name)
		d.setMessage(n, "uncordoning")
		d.requeue = requeueFast
		return false
	}
	return true
}

// uncordon finishes a completed node the controller cordoned.
func (d *decider) uncordon(n *v1alpha1.NodeStatus) bool {
	obs, seen := d.in.Nodes[n.Name]
	if seen && obs.KubeReady && !obs.Unschedulable {
		n.CordonedByController = false
		n.Message = ""
		return true
	}
	d.action(ActionUncordon, n.Name)
	d.setMessage(n, "uncordoning")
	d.requeue = requeueFast
	return false
}

func (d *decider) awaitApproval(n *v1alpha1.NodeStatus) bool {
	digest := d.st.Rollout.Digest
	if d.setPhase(n, v1alpha1.NodeAwaitingApproval) {
		d.event(false, ReasonApprovalRequired, fmt.Sprintf(
			"approve rollout digest %s in spec.rollout.approvedReboot.digest to reboot node %s", digest, n.Name))
	}
	d.setMessage(n, "the change needs a reboot; approve rollout digest "+digest)
	d.requeue = 0
	return false
}

func (d *decider) pause(n *v1alpha1.NodeStatus, reason, msg string) bool {
	msg = truncate(msg)
	if d.setPhase(n, v1alpha1.NodePaused) || n.Message != msg {
		d.event(true, reason, n.Name+": "+msg)
	}
	n.Message = msg
	d.stall = &stall{reason: reason, message: n.Name + ": " + msg}
	d.requeue = 0
	return false
}

func (d *decider) fail(n *v1alpha1.NodeStatus, msg string) bool {
	if n.CordonedByController {
		msg += "; the node stays cordoned"
	}
	if d.setPhase(n, v1alpha1.NodeFailed) {
		d.event(true, ReasonNodeFailed, n.Name+": "+msg)
	}
	d.setMessage(n, msg)
	d.stall = &stall{reason: ReasonNodeFailed, message: n.Name + ": " + n.Message}
	d.requeue = 0
	return false
}

// Gates.

type gateKind int

const (
	gateOK gateKind = iota
	gateWait
	gatePause
	gateApproval
	gateLease
)

type gate struct {
	kind   gateKind
	reason string
	msg    string
}

// rebootGates decides whether a node may be drained and rebooted. Gates that
// need a person come first, so the operator learns of them before the cluster
// is otherwise ready.
func (d *decider) rebootGates(n *v1alpha1.NodeStatus, obs Observation) gate {
	if d.in.Policy.RebootPolicy == v1alpha1.RebootPolicyNever {
		msg := "the change needs a reboot and reboots are disabled (rebootPolicy Never)"
		if len(n.RebootPaths) > 0 {
			msg += "; paths: " + strings.Join(n.RebootPaths, ", ")
		}
		return gate{kind: gatePause, reason: ReasonRebootDisabled, msg: msg}
	}
	if d.in.ApprovedDigest != d.st.Rollout.Digest {
		return gate{kind: gateApproval}
	}
	if d.in.Cluster.ControllerNode != "" && n.Name == d.in.Cluster.ControllerNode {
		return gate{kind: gatePause, reason: ReasonControllerNode,
			msg: "the controller runs on this node and never reboots the node it runs on; move it and resume"}
	}
	if isControlPlane(n, obs) {
		switch d.in.Cluster.EtcdMembers {
		case 0:
			return gate{kind: gateWait, msg: "waiting for etcd membership to be observed"}
		case 1:
			return gate{kind: gatePause, reason: ReasonSingleControlPlane,
				msg: "single control-plane node, reboot it by hand"}
		case 2:
			return gate{kind: gatePause, reason: ReasonEtcdQuorum,
				msg: "etcd has two members and loses quorum while one reboots, reboot it by hand"}
		}
	}
	if msg := d.commonGates(n, obs, true); msg != "" {
		return gate{kind: gateWait, msg: msg}
	}
	if !d.in.Cluster.HoldsLease {
		return gate{kind: gateLease, msg: "waiting for the cluster's disruption lease"}
	}
	return gate{kind: gateOK}
}

// commonGates are the preflight checks of every path. It returns why the node
// must wait, or "".
func (d *decider) commonGates(n *v1alpha1.NodeStatus, obs Observation, disruptive bool) string {
	c := d.in.Cluster
	if !c.ChecksPassing {
		d.recordHealth(metav1.ConditionFalse, "ChecksFailing", c.ChecksMessage)
		return "waiting for health checks to pass: " + c.ChecksMessage
	}
	d.recordHealth(metav1.ConditionTrue, "ChecksPassing", "cluster health checks pass")

	budget := max(d.in.Budget, 1)
	var others []string
	for _, u := range c.Unavailable {
		if u != n.Name && !slices.Contains(others, u) {
			others = append(others, u)
		}
	}
	slices.Sort(others)
	if len(others)+1 > budget {
		return fmt.Sprintf("waiting for the disruption budget: %d of %d already unavailable: %s",
			len(others), budget, strings.Join(others, ", "))
	}

	member := isControlPlane(n, obs)
	if !member && !disruptive {
		return ""
	}
	m, h := c.EtcdMembers, c.EtcdHealthyMembers
	if m == 0 {
		return "waiting for etcd membership to be observed"
	}
	quorum := m/2 + 1
	// Any disruption, even of a worker, waits for a cluster that has quorum:
	// draining moves load onto a control plane that may not be able to take it.
	if disruptive && h < quorum {
		return fmt.Sprintf("waiting for etcd quorum: %d of %d members healthy, need %d", h, m, quorum)
	}
	if !member {
		return ""
	}
	if !disruptive && m <= 2 {
		// No margin exists with one or two members, but a live apply does not
		// take the member down, so require all members healthy instead of
		// blocking the change for ever.
		if h < m || !obs.EtcdHealthy {
			return fmt.Sprintf("waiting for all etcd members to be healthy: %d of %d", h, m)
		}
		return ""
	}
	// Only a healthy member's absence costs a healthy vote.
	remaining := h
	if obs.EtcdHealthy {
		remaining--
	}
	if remaining < quorum {
		return fmt.Sprintf("waiting for etcd quorum to survive this member: %d of %d healthy, %d remain without it, need %d",
			h, m, remaining, quorum)
	}
	return ""
}

func (d *decider) recordHealth(s metav1.ConditionStatus, reason, msg string) {
	d.health = &metav1.Condition{
		Type:    v1alpha1.ConditionHealthy,
		Status:  s,
		Reason:  reason,
		Message: truncate(msg),
	}
}
