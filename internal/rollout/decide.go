package rollout

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
)

const (
	roleControlPlane = "controlplane"

	maxMessage     = 256
	maxRebootPaths = 10
	maxChanges     = 32

	requeueFast = 5 * time.Second
	requeueSlow = 10 * time.Second

	// A live apply is idempotent and is retried while the node is not in sync.
	maxApplyAttempts = 3
	applyRetryDelay  = 15 * time.Second
	// A reboot is issued at most twice, and the second time only when the
	// first provably never reached the node, see mayReissueReboot.
	maxRebootAttempts = 2
	rebootRetryDelay  = 2 * time.Minute
	// tryMargin is added to the time Applying and Verifying may take, so the
	// node's own revert timer never fires on a configuration being verified.
	tryMargin = 2 * time.Minute

	// maxSteps bounds the transitions one node takes in a single decision.
	// The longest chain without an action is Pending, Preflight, Verifying,
	// Completed, so this only guards against a bug looping forever.
	maxSteps = 8
)

// Event reasons.
const (
	ReasonRolloutStarted   = "RolloutStarted"
	ReasonRolloutCompleted = "RolloutCompleted"
	ReasonRolloutResumed   = "RolloutResumed"
	ReasonNodeCompleted    = "NodeCompleted"
	ReasonNodeFailed       = "NodeFailed"
	ReasonNodeRemoved      = "NodeRemoved"
	ReasonNodeDraining     = "NodeDraining"
	ReasonNodeRebooting    = "NodeRebooting"
	ReasonNodeUpgrading    = "NodeUpgrading"
	ReasonNodeUpgraded     = "NodeUpgraded"
	ReasonRebootReissued   = "RebootReissued"
	ReasonApprovalRequired = "ApprovalRequired"
	// ReasonApprovalUsed marks a run using an approval, and an approval
	// that an earlier run used.
	ReasonApprovalUsed = "ApprovalUsed"
	// ReasonRolloutReplaced marks a paused rollout replaced by a newer revision.
	ReasonRolloutReplaced = "RolloutReplaced"
	ReasonDiffOnly        = "DiffOnly"
	// ReasonKubernetesStep marks a rollout moving to the next step of a
	// Kubernetes upgrade.
	ReasonKubernetesStep = "KubernetesUpgradeStep"
	// ReasonHandingOver marks the leading replica handing the rollout to
	// another replica before the node it runs on is drained.
	ReasonHandingOver = "HandingOver"
	// ReasonHandoverAccepted marks the successor verifying the handover.
	ReasonHandoverAccepted = "HandoverAccepted"
)

// Reasons a rollout pauses, used for both the event and the Stalled condition.
const (
	ReasonRebootDisabled     = "RebootDisabled"
	ReasonControllerNode     = "ControllerNode"
	ReasonSingleControlPlane = "SingleControlPlane"
	ReasonEtcdQuorum         = "EtcdQuorum"
	ReasonDigestMismatch     = "DigestMismatch"
	ReasonDryRunRejected     = "DryRunRejected"
	ReasonConfigRejected     = "ConfigRejected"
	// ReasonKubernetesDowngrade means the configuration names an older
	// Kubernetes version than the node runs.
	ReasonKubernetesDowngrade = "KubernetesDowngrade"
	// ReasonTalosDowngrade means the configuration names an older Talos
	// version than the node runs, under talosUpgrade Controller.
	ReasonTalosDowngrade = "TalosDowngrade"
	// ReasonInstallerPull means a node could not pull the installer of a
	// Talos upgrade, so no node of the rollout is upgraded.
	ReasonInstallerPull = "InstallerPullFailed"
	// ReasonInstallerNotPinned means a Talos upgrade by the controller names
	// an installer without a digest.
	ReasonInstallerNotPinned = "InstallerNotPinned"
	// ReasonUnsupportedVersionStep means a Talos upgrade skips a minor
	// release, or Talos's support matrix refuses the step.
	ReasonUnsupportedVersionStep = "UnsupportedVersionStep"
	// ReasonUnsupportedKubernetes means a Kubernetes version the node would
	// run is outside what its target Talos release supports.
	ReasonUnsupportedKubernetes = "UnsupportedKubernetesVersion"
	// ReasonKubernetesVersionSkip means the configuration names a Kubernetes
	// version more than one minor release ahead of the node, under
	// kubernetesUpgrade Controller.
	ReasonKubernetesVersionSkip = "KubernetesVersionSkip"
	// ReasonKubernetesWithTalos means one rollout would upgrade both Talos
	// and Kubernetes under kubernetesUpgrade Controller.
	ReasonKubernetesWithTalos = "KubernetesWithTalosUpgrade"
	// ReasonIntermediateConfig means the intermediate configuration of a
	// Kubernetes upgrade step could not be built, or is not a live change.
	ReasonIntermediateConfig = "IntermediateConfigFailed"
	// ReasonApprovalRecord means the META key the controller records
	// approval uses in holds a value it did not write.
	ReasonApprovalRecord = "ApprovalRecordUnavailable"
	// ReasonHandoverUnverified means a replica found a handover it cannot
	// verify: it was not running when the handover was recorded, or it took
	// leadership after the deadline. The rollout is held for an operator.
	ReasonHandoverUnverified = "HandoverUnverified"
)

// Defaults match the kubebuilder defaults in api/v1alpha1. They apply when the
// controller passes a policy the API server did not default.
const (
	defaultHealthTimeout   = 10 * time.Minute
	defaultStabilization   = 30 * time.Second
	defaultRebootStabilize = 60 * time.Second
	defaultRebootTimeout   = 20 * time.Minute
	defaultDrainTimeout    = 30 * time.Minute
)

type timings struct {
	healthTimeout   time.Duration
	stabilization   time.Duration
	rebootStabilize time.Duration
	rebootTimeout   time.Duration
	drainTimeout    time.Duration
	// cooldown is the pause between nodes. Zero means none: a policy the API
	// server did not default is taken literally here.
	cooldown time.Duration
	// tryTimeout is when a tried configuration reverts on its own. It covers
	// Applying, Verifying and the stabilisation period, with a margin.
	tryTimeout time.Duration
}

func timingsFor(p v1alpha1.RolloutPolicy) timings {
	or := func(d metav1.Duration, def time.Duration) time.Duration {
		if d.Duration <= 0 {
			return def
		}
		return d.Duration
	}
	t := timings{
		healthTimeout:   or(p.HealthChecks.Timeout, defaultHealthTimeout),
		stabilization:   or(p.HealthChecks.StabilizationPeriod, defaultStabilization),
		rebootStabilize: or(p.HealthChecks.RebootStabilizationPeriod, defaultRebootStabilize),
		rebootTimeout:   or(p.RebootTimeout, defaultRebootTimeout),
		drainTimeout:    or(p.Drain.Timeout, defaultDrainTimeout),
		cooldown:        max(p.Cooldown.Duration, 0),
	}
	t.tryTimeout = 2*t.healthTimeout + t.stabilization + tryMargin
	return t
}

// stall is why the rollout cannot progress until someone acts.
type stall struct {
	reason  string
	message string
}

type decider struct {
	in      Input
	now     metav1.Time
	t       timings
	st      v1alpha1.MachineConfigSetStatus
	actions []Action
	events  []Event
	requeue time.Duration

	// health is the health evaluation made in this decision, if any.
	health *metav1.Condition
	stall  *stall
	// unreachable lists known nodes that did not answer while idle.
	unreachable []string
	// diffOnlyNodes lists nodes that differ while the mode is DiffOnly.
	diffOnlyNodes []string
	// replan is a Kubernetes step a node needs before the one the rollout
	// is in. runActive moves the rollout back to it.
	replan v1alpha1.KubernetesStep
	// replaced says why a paused rollout was replaced by a newer revision in
	// this decision, or is empty.
	replaced string
	// adopted is true once this process has settled an active rollout it
	// decides for the first time, see adopt.
	adopted bool
}

// Decide returns the next status and actions. See the package documentation.
func Decide(in Input) Decision {
	in.Nodes = resolveMissingPersisted(in.Nodes, in.Status.Nodes)
	d := &decider{
		in:  in,
		now: metav1.NewTime(in.Now),
		t:   timingsFor(in.Policy),
		st:  *in.Status.DeepCopy(),
	}
	d.syncNodes()
	if d.active() {
		d.runActive()
		d.replaceIfPaused()
	} else {
		d.runIdle()
	}
	d.st.Window = d.windowStatus()
	d.setConditions()
	return Decision{
		Status:       d.st,
		Actions:      d.actions,
		Events:       d.events,
		RequeueAfter: d.requeue,
		Adopted:      !d.active() || d.adopted,
	}
}

// resolveMissingPersisted sets PersistedInSync for nodes without a persisted
// MachineConfig resource, in a copy of nodes. Talos creates that resource only
// on a no-reboot or staged apply, and not when a node boots with its STATE
// partition as the only source, so an installed node has none until the first
// such apply. Its persisted configuration is then the one it booted with, and
// only a try has changed the active one since. The active configuration stands
// in for the persisted one unless this controller has a try outstanding on the
// node. A try someone else issued is not seen; it reverts on its own timer and
// shows as drift. Decision 21 records this.
func resolveMissingPersisted(nodes map[string]Observation, status []v1alpha1.NodeStatus) map[string]Observation {
	trying := make(map[string]bool, len(status))
	for _, n := range status {
		trying[n.Name] = n.Try != nil
	}
	out := make(map[string]Observation, len(nodes))
	for name, o := range nodes {
		if o.PersistedMissing {
			o.PersistedInSync = o.InSync && !trying[name]
		}
		out[name] = o
	}
	return out
}

func (d *decider) active() bool {
	return d.st.Rollout != nil && d.st.Rollout.Phase != v1alpha1.RolloutCompleted
}

// syncNodes rebuilds the node list from the desired nodes, in rollout order,
// keeping what status knew of each and dropping nodes no longer desired.
func (d *decider) syncNodes() {
	prev := make(map[string]v1alpha1.NodeStatus, len(d.st.Nodes))
	for _, n := range d.st.Nodes {
		prev[n.Name] = n
	}
	nodes := make([]v1alpha1.NodeStatus, 0, len(d.in.Desired.Nodes))
	for _, dn := range orderNodes(d.in.Desired.Nodes) {
		n, ok := prev[dn.Name]
		if !ok {
			// An empty phase marks a node never seen before; every path sets one.
			n = v1alpha1.NodeStatus{Name: dn.Name}
		}
		delete(prev, dn.Name)
		n.Role = dn.Role
		n.DesiredDigest = dn.Digest
		if obs, ok := d.in.Nodes[dn.Name]; ok && obs.TalosReachable {
			switch {
			case obs.Address != "":
				n.Address = obs.Address
			case n.Address == "":
				n.Address = dn.Address
			}
			if obs.TalosVersion != "" {
				n.TalosVersion = obs.TalosVersion
			}
		}
		nodes = append(nodes, n)
	}
	removed := make([]string, 0, len(prev))
	for name := range prev {
		removed = append(removed, name)
	}
	slices.Sort(removed)
	for _, name := range removed {
		msg := fmt.Sprintf("node %s is no longer in the source; it is left untouched and dropped from status", name)
		if prev[name].CordonedByController {
			msg += "; the controller cordoned it and it stays cordoned"
		}
		d.event(false, ReasonNodeRemoved, msg)
	}
	d.st.Nodes = nodes
}

// orderNodes returns the desired nodes in rollout order: workers before
// control planes, then by name. A duplicate name keeps its first entry.
func orderNodes(in []DesiredNode) []DesiredNode {
	seen := make(map[string]bool, len(in))
	out := make([]DesiredNode, 0, len(in))
	for _, n := range in {
		if seen[n.Name] {
			continue
		}
		seen[n.Name] = true
		out = append(out, n)
	}
	slices.SortStableFunc(out, func(a, b DesiredNode) int {
		ac, bc := a.Role == roleControlPlane, b.Role == roleControlPlane
		if ac != bc {
			if ac {
				return 1
			}
			return -1
		}
		return cmp.Compare(a.Name, b.Name)
	})
	return out
}

// runIdle handles a set with no active rollout: confirm the nodes are in sync,
// or start a rollout.
func (d *decider) runIdle() {
	needRollout := false
	for i := range d.st.Nodes {
		n := &d.st.Nodes[i]
		obs, reachable := d.reachable(n)
		switch {
		case reachable && obs.InSync && obs.PersistedInSync:
			d.markInSync(n)
		case d.inMaintenance(n):
			d.toMaintenance(n)
		case d.heldBy(n) != "":
			d.holdNode(n, obs, reachable)
		case !reachable && (n.Phase == "" || n.Phase == v1alpha1.NodeAwaitingNode):
			d.setPhase(n, v1alpha1.NodeAwaitingNode)
			d.setMessage(n, msgAwaitingNode)
		case !reachable:
			d.unreachable = append(d.unreachable, n.Name)
			d.setMessage(n, "Talos API not answering")
		default:
			needRollout = true
		}
	}
	if needRollout {
		if d.diffOnly() {
			d.reportOnly()
			return
		}
		d.startRollout()
		return
	}
	// A lease left over from a release that failed.
	if d.in.Cluster.HoldsLease {
		d.action(ActionReleaseLease, "")
	}
	if len(d.unreachable) > 0 || len(d.st.Nodes) == 0 {
		return
	}
	for _, n := range d.st.Nodes {
		if n.Phase != v1alpha1.NodeInSync {
			return
		}
	}
	// Every node already runs the desired configuration, as after adopting
	// existing nodes, so the revision counts as applied without a rollout.
	d.st.LastAppliedRevision = d.in.Desired.Revision
	d.st.LastAppliedDigest = d.in.Desired.Digest
}

const msgAwaitingNode = "Talos API not answering; waiting for the node to be installed"

func (d *decider) diffOnly() bool {
	return d.in.Mode != v1alpha1.ModeReconcile
}

// reportOnly records what a rollout would change and starts none: the set is
// in DiffOnly mode.
func (d *decider) reportOnly() {
	var differ []string
	for i := range d.st.Nodes {
		n := &d.st.Nodes[i]
		obs, reachable := d.reachable(n)
		if !reachable || (obs.InSync && obs.PersistedInSync) || d.heldBy(n) != "" {
			continue
		}
		d.setPhase(n, v1alpha1.NodeOutOfSync)
		d.updateDiff(n, obs)
		msg := fmt.Sprintf("%d path(s) differ", n.ChangeCount)
		if obs.InSync {
			msg = "active configuration matches but the persisted one differs"
		}
		if n.RebootRequired {
			msg += "; a reboot would be needed"
		}
		d.setMessage(n, msg+"; spec.mode is DiffOnly, nothing is applied")
		differ = append(differ, n.Name)
	}
	d.diffOnlyNodes = differ
	d.requeue = 0
}

func (d *decider) startRollout() {
	r := &v1alpha1.RolloutStatus{
		Revision:  d.in.Desired.Revision,
		Digest:    d.in.Desired.Digest,
		Phase:     v1alpha1.RolloutProgressing,
		StartedAt: d.nowPtr(),
		Message:   "rollout started",
	}
	pending := 0
	for i := range d.st.Nodes {
		n := &d.st.Nodes[i]
		obs, reachable := d.reachable(n)
		if (reachable && obs.InSync && obs.PersistedInSync) || (!reachable && n.Phase == v1alpha1.NodeAwaitingNode) ||
			n.Phase == v1alpha1.NodeMaintenance || d.heldBy(n) != "" {
			continue
		}
		d.setPhase(n, v1alpha1.NodePending)
		d.setMessage(n, "")
		if reachable {
			d.updateDiff(n, obs)
		}
		r.RequiresReboot = r.RequiresReboot || n.RebootRequired
		pending++
	}
	d.st.Rollout = r
	if d.kubernetesController() && !d.upgradesBoth() {
		if s := d.firstStep(-1); s != v1alpha1.KubernetesStepConfiguration {
			r.KubernetesStep = s
		}
	}
	// Nodes start in the next decision, so no node action runs unless the pin
	// succeeded: the controller stops at the first failing action.
	d.action(ActionPin, "")
	d.event(false, ReasonRolloutStarted, fmt.Sprintf("started rollout of revision %s, digest %s, to %d node(s)",
		r.Revision, r.Digest, pending))
	d.requeue = requeueFast
}

// runActive advances an active rollout, one node at a time.
func (d *decider) runActive() {
	r := d.st.Rollout
	if d.in.Desired.Digest != r.Digest {
		d.pauseRollout(ReasonDigestMismatch, fmt.Sprintf(
			"desired digest %s does not match the pinned rollout digest %s; the controller must pass the pinned desired state",
			d.in.Desired.Digest, r.Digest))
		return
	}
	if r.Phase == v1alpha1.RolloutFailed {
		// Decide never sets Failed on a rollout; a failed node pauses it.
		r.Phase = v1alpha1.RolloutPaused
	}
	if d.diffOnly() {
		// Nothing is issued while the mode is DiffOnly. A node mid-try reverts
		// on its own; a drained node stays cordoned. Phase clocks keep running,
		// so a long pause ends in timeouts an operator resumes from.
		d.pauseRollout(ReasonDiffOnly, "spec.mode is DiffOnly; the rollout waits until it is Reconcile")
		return
	}
	if d.in.ResumeRequested {
		// The operator has looked at the rollout, which settles a takeover.
		d.resume()
		d.adopted = true
	}
	if h := r.Hold; h != nil {
		d.pauseRollout(h.Reason, h.Message)
		return
	}
	if d.settleHandover() || d.adopt() || d.kubernetesOutage() {
		return
	}
	d.refreshWaitingNodes()
	d.refreshMaintenance()
	d.refreshHolds()
	if s := d.lateStep(); s != "" {
		d.startStep(s)
		return
	}

	for {
		i := d.currentNode()
		if i == cooldownWait {
			r.CurrentNode = ""
			r.Phase = v1alpha1.RolloutProgressing
			r.Message = fmt.Sprintf("cooling down for %s before the next node", d.t.cooldown)
			d.requeue = d.cooldownLeft()
			return
		}
		if i < 0 {
			if s := d.kubeStep(); s != "" {
				d.startStep(d.firstStep(stepIndex(s)))
				return
			}
			d.completeRollout()
			return
		}
		n := &d.st.Nodes[i]
		if d.advance(n) {
			continue
		}
		if d.replan != "" {
			d.startStep(d.replan)
			return
		}
		r.CurrentNode = n.Name
		switch n.Phase {
		case v1alpha1.NodeFailed, v1alpha1.NodePaused:
			r.Phase = v1alpha1.RolloutPaused
		case v1alpha1.NodeAwaitingApproval:
			r.Phase = v1alpha1.RolloutAwaitingApproval
		default:
			r.Phase = v1alpha1.RolloutProgressing
		}
		r.Message = n.Name + ": " + n.Message
		if s := d.kubeStep(); s != "" {
			r.Message = fmt.Sprintf("Kubernetes upgrade, %s step: %s", s, r.Message)
		}
		r.Message = truncate(r.Message)
		return
	}
}

// cooldownWait is what currentNode returns while the next node waits for the cooldown.
const cooldownWait = -2

// currentNode returns the node in progress, else the first pending node in
// order, else -1. A node in progress always wins, so a node that joins the
// rollout late never interrupts one already being worked on. A pending node
// starts only once the cooldown since the last completion has passed.
func (d *decider) currentNode() int {
	for i := range d.st.Nodes {
		n := &d.st.Nodes[i]
		if !d.terminal(n) && n.Phase != v1alpha1.NodePending {
			return i
		}
	}
	next := -1
	for i := range d.st.Nodes {
		n := &d.st.Nodes[i]
		if n.Phase != v1alpha1.NodePending {
			continue
		}
		// The kubelet step takes the control planes first. Every other
		// step and rollout keeps the order of orderNodes.
		if d.kubeStep() == v1alpha1.KubernetesStepKubelet && n.Role == roleControlPlane {
			next = i
			break
		}
		if next < 0 {
			next = i
		}
	}
	if next >= 0 && d.cooldownLeft() > 0 {
		return cooldownWait
	}
	return next
}

// cooldownLeft is how long the next node still waits after the last completion.
func (d *decider) cooldownLeft() time.Duration {
	if d.t.cooldown <= 0 {
		return 0
	}
	var last *metav1.Time
	for i := range d.st.Nodes {
		n := &d.st.Nodes[i]
		if n.Phase == v1alpha1.NodeCompleted && n.PhaseStartTime != nil && (last == nil || n.PhaseStartTime.After(last.Time)) {
			last = n.PhaseStartTime
		}
	}
	if last == nil {
		return 0
	}
	return max(d.t.cooldown-d.since(last), 0)
}

// terminal reports whether a node needs nothing more in this rollout. A
// completed node still waiting for its uncordon is not.
func (d *decider) terminal(n *v1alpha1.NodeStatus) bool {
	switch n.Phase {
	case v1alpha1.NodeInSync, v1alpha1.NodeAwaitingNode, v1alpha1.NodeHeld, v1alpha1.NodeMaintenance:
		return true
	case v1alpha1.NodeCompleted:
		return !n.CordonedByController
	}
	return false
}

// resume returns failed and paused nodes to Pending. A node keeps its cordon
// and CordonedByController, so the controller still uncordons it at the end.
// BootID is cleared: only a new pass through Draining records one and reboots.
func (d *decider) resume() {
	r := d.st.Rollout
	if r.Hold != nil {
		// A node in progress gets its full timeout again: the hold may have
		// outlasted it, and the node was left as it was meanwhile.
		for i := range d.st.Nodes {
			if n := &d.st.Nodes[i]; inProgress(n.Phase) {
				n.PhaseStartTime = d.nowPtr()
				n.HealthySince = nil
			}
		}
	}
	r.Hold = nil
	r.KubernetesAPIUnavailableSince = nil
	if h := r.Handover; h != nil && h.AcceptedBy == "" {
		r.Handover = nil
	}
	var resumed []string
	for i := range d.st.Nodes {
		n := &d.st.Nodes[i]
		if u := n.Upgrade; u != nil {
			// A pull that failed on another node paused this one.
			u.PullAttempts, u.PullError = 0, ""
		}
		if n.Phase != v1alpha1.NodeFailed && n.Phase != v1alpha1.NodePaused {
			continue
		}
		d.setPhase(n, v1alpha1.NodePending)
		d.setMessage(n, "")
		n.BootID = ""
		n.RebootCount = 0
		n.Try = nil
		if n.Upgrade != nil {
			n.Upgrade.Installed = false
		}
		resumed = append(resumed, n.Name)
	}
	if len(resumed) == 0 && r.Phase != v1alpha1.RolloutPaused {
		return
	}
	r.Phase = v1alpha1.RolloutProgressing
	r.Message = ""
	msg := "rollout resumed"
	if len(resumed) > 0 {
		msg += "; back to Pending: " + strings.Join(resumed, ", ")
	}
	d.event(false, ReasonRolloutResumed, msg)
}

// refreshWaitingNodes lets a node that was not installed when the rollout
// started join it once its Talos API answers.
func (d *decider) refreshWaitingNodes() {
	for i := range d.st.Nodes {
		n := &d.st.Nodes[i]
		if n.Phase != "" && n.Phase != v1alpha1.NodeAwaitingNode && n.Phase != v1alpha1.NodeMaintenance {
			continue
		}
		obs, reachable := d.reachable(n)
		switch {
		case d.inMaintenance(n):
			d.toMaintenance(n)
		case !reachable:
			d.setPhase(n, v1alpha1.NodeAwaitingNode)
			d.setMessage(n, msgAwaitingNode)
		case obs.InSync && obs.PersistedInSync && d.kubeStep() == "":
			// In a Kubernetes step the observation is against the step's
			// intermediate configuration; preflight passes the node instead.
			d.markInSync(n)
		default:
			d.setPhase(n, v1alpha1.NodePending)
			d.setMessage(n, "")
			d.updateDiff(n, obs)
			d.st.Rollout.RequiresReboot = d.st.Rollout.RequiresReboot || n.RebootRequired
		}
	}
}

func (d *decider) completeRollout() {
	r := d.st.Rollout
	r.Phase = v1alpha1.RolloutCompleted
	r.CompletedAt = d.nowPtr()
	r.CurrentNode = ""
	r.Handover = nil
	r.KubernetesAPIUnavailableSince = nil
	var awaiting []string
	for i := range d.st.Nodes {
		n := &d.st.Nodes[i]
		switch n.Phase {
		case v1alpha1.NodeCompleted:
			d.markInSync(n)
		case v1alpha1.NodeAwaitingNode:
			awaiting = append(awaiting, n.Name)
		}
	}
	msg := fmt.Sprintf("revision %s applied", r.Revision)
	if len(awaiting) > 0 {
		msg += "; not yet installed: " + strings.Join(awaiting, ", ")
	}
	if mm := d.maintenanceNodes(); len(mm) > 0 {
		msg += "; in maintenance mode: " + strings.Join(mm, ", ")
	}
	if held := d.heldNodes(); len(held) > 0 {
		msg += "; held, waiting for the hold to be removed: " + strings.Join(held, ", ")
	}
	r.Message = truncate(msg)
	d.st.LastAppliedRevision = r.Revision
	d.st.LastAppliedDigest = r.Digest
	d.action(ActionUnpin, "")
	if d.in.Cluster.HoldsLease {
		d.action(ActionReleaseLease, "")
	}
	d.event(false, ReasonRolloutCompleted, r.Message)
	d.requeue = 0
}

func (d *decider) pauseRollout(reason, msg string) {
	r := d.st.Rollout
	msg = truncate(msg)
	if r.Phase != v1alpha1.RolloutPaused || r.Message != msg {
		d.event(true, reason, msg)
	}
	r.Phase = v1alpha1.RolloutPaused
	r.Message = msg
	d.stall = &stall{reason: reason, message: msg}
	d.requeue = 0
}

// hold pauses the rollout until an operator resumes it. Unlike a pause, it
// is not re-evaluated: it ends only with a resume.
func (d *decider) hold(reason, msg string) {
	d.st.Rollout.Hold = &v1alpha1.RolloutHold{Reason: reason, Message: truncate(msg), Since: d.now}
	d.pauseRollout(reason, msg)
}

func (d *decider) reachable(n *v1alpha1.NodeStatus) (Observation, bool) {
	obs, ok := d.in.Nodes[n.Name]
	return obs, ok && obs.TalosReachable
}

func (d *decider) nowPtr() *metav1.Time {
	t := d.now
	return &t
}

// setPhase moves a node to a phase and restarts its phase clock. It reports
// whether the phase changed.
func (d *decider) setPhase(n *v1alpha1.NodeStatus, p v1alpha1.NodePhase) bool {
	if n.Phase == p {
		return false
	}
	n.Phase = p
	n.PhaseStartTime = d.nowPtr()
	n.HealthySince = nil
	n.LastAction = nil
	return true
}

func (d *decider) setMessage(n *v1alpha1.NodeStatus, msg string) {
	n.Message = truncate(msg)
}

func (d *decider) markInSync(n *v1alpha1.NodeStatus) {
	d.setPhase(n, v1alpha1.NodeInSync)
	n.AppliedDigest = n.DesiredDigest
	n.RebootRequired = false
	n.RebootPaths = nil
	n.Changes = nil
	n.ChangeCount = 0
	n.PersistedInSync = true
	n.BootID = ""
	n.RebootCount = 0
	n.Try = nil
	n.Upgrade = nil
	n.HealthySince = nil
	n.Message = ""
}

// updateDiff copies what the comparison found into the node's status.
func (d *decider) updateDiff(n *v1alpha1.NodeStatus, obs Observation) {
	n.RebootRequired = obs.NeedsReboot
	n.RebootPaths = nil
	if obs.NeedsReboot && len(obs.RebootPaths) > 0 {
		n.RebootPaths = slices.Clone(obs.RebootPaths[:min(len(obs.RebootPaths), maxRebootPaths)])
	}
	n.Changes = nil
	if len(obs.Changes) > 0 {
		n.Changes = slices.Clone(obs.Changes[:min(len(obs.Changes), maxChanges)])
	}
	n.ChangeCount = clampInt32(max(obs.ChangeCount, len(obs.Changes)))
	n.PersistedInSync = obs.PersistedInSync
	if plan, _ := d.versionPlan(n, obs); plan == versionUpgrade {
		// The upgrade reboots the node, so it needs the same approval.
		n.RebootRequired = true
		for _, c := range obs.Changes {
			if c.Class == classUpgrade && len(n.RebootPaths) < maxRebootPaths && !slices.Contains(n.RebootPaths, c.Path) {
				n.RebootPaths = append(n.RebootPaths, c.Path)
			}
		}
	}
}

// classUpgrade is diff.Upgrade; this package does not import diff.
const classUpgrade = "Upgrade"

func clampInt32(v int) int32 {
	if v > math.MaxInt32 {
		return math.MaxInt32
	}
	if v < 0 {
		return 0
	}
	return int32(v)
}

func (d *decider) action(t ActionType, node string) {
	d.actions = append(d.actions, Action{Type: t, Node: node})
}

func (d *decider) event(warning bool, reason, msg string) {
	d.events = append(d.events, Event{Warning: warning, Reason: reason, Message: truncate(msg)})
}

func (d *decider) since(t *metav1.Time) time.Duration {
	if t == nil {
		return 0
	}
	return d.now.Sub(t.Time)
}

func isControlPlane(n *v1alpha1.NodeStatus, obs Observation) bool {
	return n.Role == roleControlPlane || obs.EtcdMember
}

func truncate(s string) string {
	r := []rune(s)
	if len(r) <= maxMessage {
		return s
	}
	return string(r[:maxMessage-3]) + "..."
}
