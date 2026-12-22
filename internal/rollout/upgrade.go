package rollout

import (
	"fmt"
	"slices"
	"strings"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
)

// maxPullAttempts bounds the installer pulls per node before the rollout pauses.
const maxPullAttempts = 3

// upgradePreflight takes a node that needs a newer Talos version up to its
// drain. The configuration composed for the new version is not dry-run here:
// the old version may not know its fields. It is dry-run in Preflight after
// the upgrade, before anything of it is applied.
func (d *decider) upgradePreflight(n *v1alpha1.NodeStatus, obs Observation) bool {
	d.planUpgrade(n, obs)
	d.st.Rollout.RequiresReboot = true
	if done := d.pullInstallers(n); !done {
		return false
	}
	g, ok := d.preflightGates(n, obs, d.t.operation(true), "the drain and Talos upgrade of "+n.Name)
	if !ok {
		return false
	}
	switch g.kind {
	case gateOK:
		return d.toDraining(n, obs)
	case gateHandover:
		return d.handOver(n)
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

// planUpgrade records the upgrade a node needs, keeping what is known of it
// while the target stays the same.
func (d *decider) planUpgrade(n *v1alpha1.NodeStatus, obs Observation) {
	want := d.desiredNode(n.Name).TalosVersion
	if u := n.Upgrade; u != nil && u.To == want && !u.Done {
		return
	}
	n.Upgrade = &v1alpha1.UpgradeStatus{From: obs.TalosVersion, To: want}
}

// pullInstallers pulls the installer on every node of the rollout that needs
// an upgrade before the first of them is drained, so an image the nodes
// cannot pull stops the rollout before any node is disrupted. It reports
// true once every such node has pulled. Nodes that are not reachable are
// left out; they pull before their own upgrade.
func (d *decider) pullInstallers(cur *v1alpha1.NodeStatus) bool {
	if reason, msg := d.refusedUpgrade(cur); reason != "" {
		d.pause(cur, reason, msg)
		return false
	}
	var waiting, failed []string
	for i := range d.st.Nodes {
		n := &d.st.Nodes[i]
		if n != cur && d.terminal(n) {
			continue
		}
		obs, ok := d.reachable(n)
		if !ok {
			continue
		}
		if plan, _ := d.versionPlan(n, obs); plan != versionUpgrade {
			continue
		}
		d.planUpgrade(n, obs)
		u := n.Upgrade
		switch {
		case u.Pulled:
			continue
		case d.inFlight(n.Name, ActionPullInstaller):
			waiting = append(waiting, n.Name)
			continue
		case u.PullIssuedAt != nil && d.since(u.PullIssuedAt) < applyRetryDelay:
			// In flight, not recorded yet, or failed and not due again.
			waiting = append(waiting, n.Name)
			continue
		case u.PullAttempts >= maxPullAttempts:
			msg := n.Name
			if u.PullError != "" {
				msg += ": " + u.PullError
			}
			failed = append(failed, msg)
			continue
		}
		u.PullAttempts++
		u.PullIssuedAt = d.nowPtr()
		u.PullError = ""
		d.action(ActionPullInstaller, n.Name)
		waiting = append(waiting, n.Name)
	}
	if len(failed) > 0 {
		d.pause(cur, ReasonInstallerPull, fmt.Sprintf("the Talos installer could not be pulled in %d attempts on %s; no node is upgraded",
			maxPullAttempts, strings.Join(failed, "; ")))
		return false
	}
	if len(waiting) > 0 {
		slices.Sort(waiting)
		d.waitPreflight(cur, "pulling the Talos installer on "+strings.Join(waiting, ", "))
		d.requeue = requeueFast
		return false
	}
	return true
}

// refusedUpgrade returns the first refusal among the other nodes of the
// rollout that need an upgrade, prefixed with the node's name, so that no
// installer is pulled anywhere for a rollout that would stop partway.
func (d *decider) refusedUpgrade(cur *v1alpha1.NodeStatus) (reason, msg string) {
	for i := range d.st.Nodes {
		n := &d.st.Nodes[i]
		if n == cur || d.terminal(n) {
			continue
		}
		obs, ok := d.reachable(n)
		if !ok {
			continue
		}
		if plan, _ := d.versionPlan(n, obs); plan != versionUpgrade {
			continue
		}
		if reason, msg := d.upgradeRefusal(n, obs); reason != "" {
			return reason, n.Name + ": " + msg
		}
	}
	return "", ""
}

// inFlight reports whether the controller still runs the operation for the node.
func (d *decider) inFlight(node string, t ActionType) bool {
	return slices.Contains(d.in.InFlight[node], t)
}

// upgrading installs the new Talos version into the inactive boot slot of a
// drained node, then reboots it through the same gates as a staged
// configuration. The installer's own failure is final: Talos reports it as a
// non-zero exit code, and installing again would only repeat it.
func (d *decider) upgrading(n *v1alpha1.NodeStatus) bool {
	u := n.Upgrade
	obs, ok := d.reachable(n)
	if !u.Installed {
		last := n.LastAction
		switch {
		case last == nil || last.Type != string(ActionUpgrade):
			d.issue(n, ActionUpgrade)
			d.event(false, ReasonNodeUpgrading, fmt.Sprintf("installing Talos %s on node %s", u.To, n.Name))
			d.setMessage(n, fmt.Sprintf("installing Talos %s into the inactive boot slot", u.To))
			d.requeue = requeueFast
			return false
		case d.inFlight(n.Name, ActionUpgrade):
			// Pull and install take longer than the retry delay, and the
			// reboot timeout counts from the drain; neither applies while
			// the call runs.
			d.setMessage(n, fmt.Sprintf("installing Talos %s into the inactive boot slot", u.To))
			d.requeue = requeueFast
			return false
		case last.Acknowledged:
			u.Installed = true
		case last.Rejected:
			return d.fail(n, fmt.Sprintf("the Talos %s installer failed: %s", u.To, last.Error))
		case last.Error != "" && last.Attempt >= maxApplyAttempts:
			// The last attempt failed; another delay would tell no more.
			return d.fail(n, fmt.Sprintf("installing Talos %s did not succeed in %d attempts: %s", u.To, last.Attempt, last.Error))
		case !ok || d.since(&last.IssuedAt) < applyRetryDelay:
			// The timeout counts only while no attempt can be made: an
			// install interrupted by a restart after a long run is
			// repeated, within the attempts, rather than failed.
			if d.since(n.PhaseStartTime) >= d.t.rebootTimeout {
				return d.fail(n, fmt.Sprintf("Talos %s not installed within %s", u.To, d.t.rebootTimeout))
			}
			d.setMessage(n, fmt.Sprintf("installing Talos %s into the inactive boot slot", u.To))
			d.requeue = requeueFast
			return false
		case last.Attempt >= maxApplyAttempts:
			msg := fmt.Sprintf("installing Talos %s did not succeed in %d attempts", u.To, last.Attempt)
			if last.Error != "" {
				msg += ": " + last.Error
			}
			return d.fail(n, msg)
		default:
			// A transport failure or a controller restart mid-install. The
			// inactive slot holds nothing the node uses yet, so installing
			// again is safe.
			d.issue(n, ActionUpgrade)
			d.setMessage(n, fmt.Sprintf("installing Talos %s, attempt %d of %d", u.To, n.LastAction.Attempt, maxApplyAttempts))
			d.requeue = requeueFast
			return false
		}
	}
	if !ok {
		d.setMessage(n, fmt.Sprintf("Talos %s installed; waiting for the Talos API to answer", u.To))
		d.requeue = requeueFast
		return false
	}
	return d.rebootStaged(n, obs, fmt.Sprintf("Talos %s installed", u.To), "Talos "+u.To)
}

// recoverUpgrade waits for a node rebooted after an upgrade to run the new
// version, then sends it back to Preflight, where the configuration composed
// for that version is dry-run and applied through the usual path. The node
// stays cordoned until that completes.
func (d *decider) recoverUpgrade(n *v1alpha1.NodeStatus) bool {
	u := n.Upgrade
	obs, ok := d.reachable(n)
	if ok && obs.TalosHealthy && obs.TalosVersion == u.To && d.kubeReady(obs) {
		u.Done = true
		// The upgrade's reboot is done; the configuration may need its own,
		// and the re-issue rule counts reboots per change.
		n.BootID = ""
		n.RebootCount = 0
		d.event(false, ReasonNodeUpgraded, fmt.Sprintf("node %s runs Talos %s", n.Name, u.To))
		d.setPhase(n, v1alpha1.NodePreflight)
		d.setMessage(n, fmt.Sprintf("upgraded to Talos %s; applying the configuration", u.To))
		return true
	}
	// Only judged once Talos is healthy: during boot apid answers before the
	// machine stage is running.
	if ok && obs.TalosHealthy && obs.TalosVersion != "" && obs.TalosVersion != u.To {
		return d.fail(n, fmt.Sprintf("node booted Talos %s instead of %s; the new boot slot did not come up and Talos fell back", obs.TalosVersion, u.To))
	}
	why := "Talos API not answering"
	switch {
	case !ok:
	case !obs.TalosHealthy:
		why = "Talos services not healthy"
	case obs.TalosVersion == "":
		why = "Talos version unknown"
	case !d.kubeReady(obs):
		why = "Kubernetes node not Ready"
	}
	if d.since(n.PhaseStartTime) >= d.t.healthTimeout {
		return d.fail(n, fmt.Sprintf("node not ready on Talos %s within %s after the reboot: %s", u.To, d.t.healthTimeout, why))
	}
	d.setMessage(n, fmt.Sprintf("recovering after the upgrade to Talos %s: %s", u.To, why))
	d.requeue = requeueFast
	return false
}
