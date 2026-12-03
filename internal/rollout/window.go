package rollout

import (
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
	"github.com/containdk/talos-machineconfig-controller/internal/window"
)

// Reasons of the upgrade window.
const (
	// ReasonWindowInvalid means spec.rollout.window cannot be evaluated, so
	// no disruptive operation starts.
	ReasonWindowInvalid = "InvalidUpgradeWindow"
	// ReasonWindowTooShort means no upgrade window ahead is long enough for
	// a node operation with the configured timeouts.
	ReasonWindowTooShort = "UpgradeWindowTooShort"
	// ReasonWindowClosed marks a drained node returned to service because
	// the window closes before its reboot or upgrade could finish.
	ReasonWindowClosed = "UpgradeWindowClosed"
)

// maxWindowRequeue bounds the wait for a window between reconciles, so a
// change to the window or the cluster is seen without a source change.
const maxWindowRequeue = 5 * time.Minute

// afterDrain is the longest a node takes from the end of its drain to the
// end of its verification, by the timeouts the controller enforces on each
// phase. For a reboot: staging, the reboot, recovery and verification. For a
// Talos upgrade: the install, the reboot and recovery on the new version.
func (t timings) afterDrain(upgrade bool) time.Duration {
	if upgrade {
		return 2*t.rebootTimeout + t.healthTimeout
	}
	return t.rebootTimeout + 3*t.healthTimeout
}

// operation is the longest a disruptive node operation takes, drain included.
func (t timings) operation(upgrade bool) time.Duration {
	return t.drainTimeout + t.afterDrain(upgrade)
}

// windowCheck says whether an operation that takes up to need may start
// now. It returns "" when it may. Otherwise it returns why not, with a
// reason when an operator has to act, and how long until it may start.
func (d *decider) windowCheck(need time.Duration, what string) (reason, msg string, wait time.Duration) {
	if d.in.WindowError != "" {
		return ReasonWindowInvalid, fmt.Sprintf("spec.rollout.window cannot be used: %s; %s does not start until it is fixed", d.in.WindowError, what), 0
	}
	w := d.in.Window
	if w == nil {
		return "", "", 0
	}
	start, ok := w.NextFit(d.in.Now, need)
	if !ok {
		return ReasonWindowTooShort, fmt.Sprintf(
			"%s takes up to %s with the configured timeouts, and no upgrade window in the next %d days or in the configured ranges is open that long; lengthen the window or shorten the timeouts",
			what, need, int(window.Horizon.Hours()/24)), 0
	}
	if !start.After(d.in.Now) {
		return "", "", 0
	}
	state := "the window is closed"
	if st := w.At(d.in.Now); st.Open {
		state = "the window closes at " + d.windowTime(st.Closes)
	}
	return "", fmt.Sprintf("waiting for the upgrade window: %s takes up to %s with the configured timeouts and %s; it can start at %s",
		what, need, state, d.windowTime(start)), start.Sub(d.in.Now)
}

// windowGate holds a node in Preflight until its operation fits in the
// window. It reports true when the node waits. A node the controller had
// cordoned, as one returned to service at the window's cutoff, is uncordoned
// while it waits.
func (d *decider) windowGate(n *v1alpha1.NodeStatus, obs Observation, need time.Duration, what string) bool {
	reason, msg, wait := d.windowCheck(need, what)
	if msg == "" {
		return false
	}
	d.releaseCordon(n, obs)
	if reason != "" {
		d.pause(n, reason, msg)
		return true
	}
	d.waitPreflight(n, msg)
	d.requeue = min(max(wait, requeueSlow), maxWindowRequeue)
	return true
}

// releaseCordon uncordons a node the controller cordoned, and forgets the
// cordon once the node is seen schedulable.
func (d *decider) releaseCordon(n *v1alpha1.NodeStatus, obs Observation) {
	if !n.CordonedByController {
		return
	}
	if obs.KubeReady && !obs.Unschedulable {
		n.CordonedByController = false
		return
	}
	d.action(ActionUncordon, n.Name)
}

// installStarted reports whether a draining node has had its next boot
// changed: a staged configuration, a Talos install, or a reboot issued in
// this pass. Such a node finishes its operation whatever the window.
func installStarted(n *v1alpha1.NodeStatus, obs Observation, reachable bool) bool {
	if n.RebootCount > 0 {
		return true
	}
	if u := n.Upgrade; u != nil && !u.Done {
		return u.Installed
	}
	return reachable && obs.PersistedInSync
}

// windowCutoff returns why a draining node may not go on to its stage or
// install, or "" when it may: the window closes before the rest of the
// operation could finish.
func (d *decider) windowCutoff(n *v1alpha1.NodeStatus) string {
	upgrade := n.Upgrade != nil && !n.Upgrade.Done
	what := "the reboot"
	if upgrade {
		what = "the Talos upgrade"
	}
	need := d.t.afterDrain(upgrade)
	if _, msg, _ := d.windowCheck(need, what); msg == "" {
		return ""
	}
	if d.in.WindowError != "" {
		return "spec.rollout.window cannot be used: " + d.in.WindowError
	}
	return fmt.Sprintf("the upgrade window does not leave the %s %s needs after the drain", need, what)
}

// returnToService stops the drain of a node whose stage or install has not
// started and uncordons it. Nothing on the node changed, so it serves again
// and waits in Preflight for the next window.
func (d *decider) returnToService(n *v1alpha1.NodeStatus, why string) bool {
	d.setPhase(n, v1alpha1.NodePreflight)
	msg := why + "; the drain stopped and the node returns to service unchanged until the next window"
	if n.CordonedByController {
		d.action(ActionUncordon, n.Name)
	}
	d.event(false, ReasonWindowClosed, n.Name+": "+msg)
	d.setMessage(n, msg)
	d.requeue = requeueFast
	return false
}

func (d *decider) windowTime(t time.Time) string {
	if d.in.Window != nil {
		t = t.In(d.in.Window.Location())
	}
	return t.Format("2006-01-02 15:04 MST")
}

// windowStatus reports the window for status, or nil without one.
func (d *decider) windowStatus() *v1alpha1.WindowStatus {
	if d.in.WindowError != "" {
		return &v1alpha1.WindowStatus{Message: truncate(d.in.WindowError)}
	}
	if d.in.Window == nil {
		return nil
	}
	st := d.in.Window.At(d.in.Now)
	ws := &v1alpha1.WindowStatus{Open: st.Open}
	if st.Open {
		t := metav1.NewTime(st.Closes)
		ws.ClosesAt = &t
	}
	if !st.Opens.IsZero() {
		t := metav1.NewTime(st.Opens)
		ws.NextOpening = &t
	}
	return ws
}
