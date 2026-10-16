package rollout

import (
	"cmp"
	"fmt"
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

	requeueFast = 5 * time.Second
	requeueSlow = 10 * time.Second

	// A live apply is idempotent and is retried while the node is not in sync.
	maxApplyAttempts = 3
	applyRetryDelay  = 15 * time.Second
	// A reboot is issued at most twice, and the second time only when the
	// first provably never reached the node, see mayReissueReboot.
	maxRebootAttempts = 2
	rebootRetryDelay  = 2 * time.Minute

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
	ReasonRebootReissued   = "RebootReissued"
	ReasonApprovalRequired = "ApprovalRequired"
)

// Reasons a rollout pauses, used for both the event and the Stalled condition.
const (
	ReasonRebootDisabled     = "RebootDisabled"
	ReasonControllerNode     = "ControllerNode"
	ReasonSingleControlPlane = "SingleControlPlane"
	ReasonEtcdQuorum         = "EtcdQuorum"
	ReasonDigestMismatch     = "DigestMismatch"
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
}

func timingsFor(p v1alpha1.RolloutPolicy) timings {
	or := func(d metav1.Duration, def time.Duration) time.Duration {
		if d.Duration <= 0 {
			return def
		}
		return d.Duration
	}
	return timings{
		healthTimeout:   or(p.HealthChecks.Timeout, defaultHealthTimeout),
		stabilization:   or(p.HealthChecks.StabilizationPeriod, defaultStabilization),
		rebootStabilize: or(p.HealthChecks.RebootStabilizationPeriod, defaultRebootStabilize),
		rebootTimeout:   or(p.RebootTimeout, defaultRebootTimeout),
		drainTimeout:    or(p.Drain.Timeout, defaultDrainTimeout),
	}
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
}

// Decide returns the next status and actions. See the package documentation.
func Decide(in Input) Decision {
	d := &decider{
		in:  in,
		now: metav1.NewTime(in.Now),
		t:   timingsFor(in.Policy),
		st:  *in.Status.DeepCopy(),
	}
	d.syncNodes()
	if d.active() {
		d.runActive()
	} else {
		d.runIdle()
	}
	d.setConditions()
	return Decision{
		Status:       d.st,
		Actions:      d.actions,
		Events:       d.events,
		RequeueAfter: d.requeue,
	}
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
		case reachable && obs.InSync:
			d.markInSync(n)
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
		if (reachable && obs.InSync) || (!reachable && n.Phase == v1alpha1.NodeAwaitingNode) {
			continue
		}
		d.setPhase(n, v1alpha1.NodePending)
		d.setMessage(n, "")
		if reachable {
			d.updateRebootInfo(n, obs)
		}
		r.RequiresReboot = r.RequiresReboot || n.RebootRequired
		pending++
	}
	d.st.Rollout = r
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
	if d.in.ResumeRequested {
		d.resume()
	}
	d.refreshWaitingNodes()

	for {
		i := d.currentNode()
		if i < 0 {
			d.completeRollout()
			return
		}
		n := &d.st.Nodes[i]
		if d.advance(n) {
			continue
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
		r.Message = truncate(n.Name + ": " + n.Message)
		return
	}
}

// currentNode returns the node in progress, else the first pending node in
// order, else -1. A node in progress always wins, so a node that joins the
// rollout late never interrupts one already being worked on.
func (d *decider) currentNode() int {
	for i := range d.st.Nodes {
		n := &d.st.Nodes[i]
		if !d.terminal(n) && n.Phase != v1alpha1.NodePending {
			return i
		}
	}
	for i := range d.st.Nodes {
		if d.st.Nodes[i].Phase == v1alpha1.NodePending {
			return i
		}
	}
	return -1
}

// terminal reports whether a node needs nothing more in this rollout. A
// completed node still waiting for its uncordon is not.
func (d *decider) terminal(n *v1alpha1.NodeStatus) bool {
	switch n.Phase {
	case v1alpha1.NodeInSync, v1alpha1.NodeAwaitingNode:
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
	var resumed []string
	for i := range d.st.Nodes {
		n := &d.st.Nodes[i]
		if n.Phase != v1alpha1.NodeFailed && n.Phase != v1alpha1.NodePaused {
			continue
		}
		d.setPhase(n, v1alpha1.NodePending)
		d.setMessage(n, "")
		n.BootID = ""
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
		if n.Phase != "" && n.Phase != v1alpha1.NodeAwaitingNode {
			continue
		}
		obs, reachable := d.reachable(n)
		switch {
		case !reachable:
			d.setPhase(n, v1alpha1.NodeAwaitingNode)
			d.setMessage(n, msgAwaitingNode)
		case obs.InSync:
			d.markInSync(n)
		default:
			d.setPhase(n, v1alpha1.NodePending)
			d.setMessage(n, "")
			d.updateRebootInfo(n, obs)
			d.st.Rollout.RequiresReboot = d.st.Rollout.RequiresReboot || n.RebootRequired
		}
	}
}

func (d *decider) completeRollout() {
	r := d.st.Rollout
	r.Phase = v1alpha1.RolloutCompleted
	r.CompletedAt = d.nowPtr()
	r.CurrentNode = ""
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
	n.BootID = ""
	n.HealthySince = nil
	n.Message = ""
}

func (d *decider) updateRebootInfo(n *v1alpha1.NodeStatus, obs Observation) {
	n.RebootRequired = obs.NeedsReboot
	n.RebootPaths = nil
	if obs.NeedsReboot && len(obs.RebootPaths) > 0 {
		n.RebootPaths = slices.Clone(obs.RebootPaths[:min(len(obs.RebootPaths), maxRebootPaths)])
	}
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
