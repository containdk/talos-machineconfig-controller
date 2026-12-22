package rollout

import (
	"fmt"
	"slices"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/version"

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
	case v1alpha1.NodePending, v1alpha1.NodeOutOfSync:
		d.setPhase(n, v1alpha1.NodePreflight)
		return true
	case v1alpha1.NodePaused:
		if la := n.LastAction; la != nil && la.Rejected {
			// The node refused the bytes. Nothing but a new revision or a
			// resume can change that, so the pause is latched rather than
			// re-evaluated like the other pauses.
			reason := ReasonConfigRejected
			if la.Type == string(ActionDryRun) {
				reason = ReasonDryRunRejected
			}
			d.stall = &stall{reason: reason, message: n.Name + ": " + n.Message}
			d.requeue = 0
			return false
		}
		return d.preflight(n)
	case v1alpha1.NodePreflight, v1alpha1.NodeAwaitingApproval:
		// Approval and pauses are gates, re-evaluated every decision, so an
		// approval or a fixed cause lets the node continue. Failed is not.
		return d.preflight(n)
	case v1alpha1.NodeApplying:
		return d.applying(n)
	case v1alpha1.NodeCommitting:
		return d.committing(n)
	case v1alpha1.NodeDraining:
		return d.draining(n)
	case v1alpha1.NodeStaging:
		return d.staging(n)
	case v1alpha1.NodeUpgrading:
		return d.upgrading(n)
	case v1alpha1.NodeRebooting:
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

// preflight validates the configuration on the node with a dry run before any
// gate, so an invalid configuration never drains a node or asks for an
// approval. Then it checks the gates of the path the change needs.
func (d *decider) preflight(n *v1alpha1.NodeStatus) bool {
	obs, ok := d.reachable(n)
	if !ok {
		return d.waitPreflight(n, "waiting for the Talos API to answer")
	}
	if obs.StepError != "" && d.kubeStep() != "" {
		return d.pause(n, ReasonIntermediateConfig, fmt.Sprintf("the intermediate configuration of the %s step cannot be built: %s", d.kubeStep(), obs.StepError))
	}
	d.updateDiff(n, obs)
	if obs.InSync && obs.PersistedInSync {
		if d.st.Rollout.KubernetesStep != "" && n.Try == nil {
			// A step of a Kubernetes upgrade, or the configuration after
			// one, with nothing to change on this node. Every node passes
			// through every step, and a node the step leaves alone needs no
			// stabilisation period.
			if d.kubeStep() != "" {
				d.setPhase(n, v1alpha1.NodeInSync)
				d.setMessage(n, "")
			} else {
				d.markInSync(n)
			}
			return true
		}
		// Applied by someone else, such as an operator rebooting a single
		// control plane by hand. It is verified like any other node.
		d.toVerifying(n)
		return true
	}
	if obs.InSync {
		// Active but not persisted: a try this controller lost track of, or
		// one someone else issued. It is verified like any other try and
		// committed only after the stabilisation period. Its timer is
		// unknown, so the commit carries no deadline, only the boot ID check.
		if n.Try == nil || n.Try.BootID != obs.BootID {
			n.Try = &v1alpha1.TryStatus{BootID: obs.BootID}
		}
		d.toVerifying(n)
		return true
	}
	// Nothing new starts while the cluster is held or the node runs another
	// Talos or Kubernetes version than its configuration names.
	if msg := d.held(); msg != "" {
		return d.waitPreflight(n, msg)
	}
	plan, msg := d.versionPlan(n, obs)
	switch plan {
	case versionWait:
		return d.waitPreflight(n, msg)
	case versionDowngrade:
		return d.pause(n, ReasonTalosDowngrade, msg)
	}
	kp := d.kubernetesPlan(n, obs)
	if len(kp.downgrades) > 0 {
		return d.pause(n, ReasonKubernetesDowngrade, kp.downgradeMessage())
	}
	// A revision that upgrades both Talos and Kubernetes is refused before
	// either version is checked against the support matrix: the matrix is
	// to be checked for the separate revisions.
	if d.upgradesBoth() {
		return d.pause(n, ReasonKubernetesWithTalos, msgUpgradesBoth)
	}
	if plan == versionUpgrade {
		if reason, why := d.upgradeRefusal(n, obs); reason != "" {
			return d.pause(n, reason, why)
		}
		// A Kubernetes version that waits for its own upgrade does not stop
		// the Talos upgrade; it is checked again before the configuration
		// is applied.
		return d.upgradePreflight(n, obs)
	}
	// The step comes before the support matrix, as for a Talos upgrade.
	if len(kp.skips) > 0 {
		return d.pause(n, ReasonKubernetesVersionSkip, kp.skipMessage())
	}
	if why := d.kubernetesSupport(n, obs, false); why != "" {
		return d.pause(n, ReasonUnsupportedKubernetes, why)
	}
	if kp.first < stepIndex(d.st.Rollout.KubernetesStep) {
		// The node needs an earlier step than the rollout is in: a node that
		// joined late, or a rollout that started without one. Every node
		// goes through that step again before anything moves past it.
		d.replan = kubernetesSteps[kp.first]
		return false
	}
	if d.kubeStep() != "" {
		return d.kubernetesPreflight(n, obs, kp)
	}
	if len(kp.waits) > 0 {
		return d.waitPreflight(n, kp.waitMessage())
	}
	if done := d.dryRun(n); !done {
		return false
	}
	if obs.NeedsReboot {
		g, ok := d.preflightGates(n, obs, d.t.operation(false), "the drain and reboot of "+n.Name)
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
	if msg := d.commonGates(n, obs, false); msg != "" {
		return d.waitPreflight(n, msg)
	}
	return d.toApplying(n)
}

// dryRun asks the node to validate the configuration against its own state.
// It reports true once the node accepted it. A rejection pauses the node: the
// configuration in Git is wrong for this node, and only a new revision or a
// resume after a fix should retry it.
func (d *decider) dryRun(n *v1alpha1.NodeStatus) bool {
	last := n.LastAction
	if last == nil || last.Type != string(ActionDryRun) {
		// The phase is set first: setPhase clears LastAction on a change.
		d.setPhase(n, v1alpha1.NodePreflight)
		d.issue(n, ActionDryRun)
		d.setMessage(n, "validating the configuration on the node")
		d.requeue = requeueFast
		return false
	}
	if last.Acknowledged {
		return true
	}
	if last.Rejected {
		d.pause(n, ReasonDryRunRejected, "the node rejected the configuration: "+last.Error)
		return false
	}
	// A transport failure, or not recorded yet because the controller is
	// still running it or died before it did. A dry run changes nothing, so
	// it is simply issued again. A failure on the last attempt fails the
	// node at once rather than after another delay.
	if d.since(&last.IssuedAt) >= applyRetryDelay || (last.Error != "" && last.Attempt >= maxApplyAttempts) {
		if last.Attempt >= maxApplyAttempts {
			msg := fmt.Sprintf("the dry run did not succeed in %d attempts", last.Attempt)
			if last.Error != "" {
				msg += ": " + last.Error
			}
			d.fail(n, msg)
			return false
		}
		d.setPhase(n, v1alpha1.NodePreflight)
		d.issue(n, ActionDryRun)
	}
	d.setPhase(n, v1alpha1.NodePreflight)
	d.setMessage(n, "validating the configuration on the node")
	d.requeue = requeueFast
	return false
}

func (d *decider) waitPreflight(n *v1alpha1.NodeStatus, msg string) bool {
	d.setPhase(n, v1alpha1.NodePreflight)
	d.setMessage(n, msg)
	d.requeue = requeueSlow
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
	a := Action{Type: t, Node: n.Name}
	obs := d.in.Nodes[n.Name]
	switch t {
	case ActionApplyTry:
		a.TryTimeout = d.t.tryTimeout
		// The commit has to land before the node's own revert timer fires,
		// with a margin for the call to reach the node.
		deadline := metav1.NewTime(d.now.Add(d.t.tryTimeout - tryMargin))
		n.Try = &v1alpha1.TryStatus{StartedAt: d.nowPtr(), BootID: obs.BootID, CommitDeadline: &deadline}
	case ActionCommit:
		if n.Try != nil {
			a.ExpectBootID = n.Try.BootID
			if n.Try.CommitDeadline != nil {
				a.Deadline = n.Try.CommitDeadline.Time
			}
		}
	case ActionReboot:
		n.RebootCount++
		a.ForfeitEtcd = d.controlPlane(n, obs) && d.in.Cluster.EtcdMembers > 1
	}
	d.actions = append(d.actions, a)
}

// commitDeadlinePassed reports whether the try's commit window has closed.
// A commit after it could land after the node reverted and persist the
// reverted configuration unchecked, so the node fails instead.
func (d *decider) commitDeadlinePassed(n *v1alpha1.NodeStatus) bool {
	return n.Try != nil && n.Try.CommitDeadline != nil && !d.now.Time.Before(n.Try.CommitDeadline.Time)
}

const msgCommitWindowClosed = "the commit window of the try closed before the configuration was committed; the node reverts on its own, resume to try again"

// held returns why nothing new may start on the cluster, or "".
func (d *decider) held() string {
	holds := d.in.Cluster.Holds
	if msg := d.kubernetesFound(); msg != "" {
		holds = append([]string{msg}, holds...)
	}
	if len(holds) == 0 {
		return ""
	}
	return "held: " + strings.Join(holds, "; ")
}

type versionPlanKind int

const (
	versionSame versionPlanKind = iota
	versionWait
	versionUpgrade
	versionDowngrade
)

// versionPlan says what a node whose Talos version differs from the one its
// configuration was composed for does before the configuration applies. An
// unknown version on either side plans nothing, as before.
//
// With talosUpgrade External the node waits for another tool to upgrade it,
// in either direction. With Controller this controller upgrades it to a
// newer version, and refuses an older one or one it cannot order: a
// downgrade is a separate decision Git should not make by accident.
func (d *decider) versionPlan(n *v1alpha1.NodeStatus, obs Observation) (versionPlanKind, string) {
	want := d.desiredNode(n.Name).TalosVersion
	have := obs.TalosVersion
	if want == "" || have == "" || want == have {
		return versionSame, ""
	}
	if d.in.Policy.TalosUpgrade != v1alpha1.TalosUpgradeController {
		return versionWait, fmt.Sprintf("node runs Talos %s and the configuration was composed for %s; waiting for the upgrade", have, want)
	}
	cmp, ok := compareVersions(want, have)
	switch {
	case !ok:
		return versionDowngrade, fmt.Sprintf("node runs Talos %s and the configuration was composed for %s, which cannot be ordered; the controller only upgrades", have, want)
	case cmp < 0:
		return versionDowngrade, fmt.Sprintf("node runs Talos %s and the configuration was composed for the older %s; the controller does not downgrade Talos", have, want)
	}
	return versionUpgrade, fmt.Sprintf("upgrade Talos from %s to %s", have, want)
}

// desiredNode returns the node's desired state, or the zero value.
func (d *decider) desiredNode(name string) DesiredNode {
	for _, dn := range d.in.Desired.Nodes {
		if dn.Name == name {
			return dn
		}
	}
	return DesiredNode{}
}

// compareVersions orders two versions, a pre-release before its release. It
// reports false when either does not parse.
func compareVersions(a, b string) (int, bool) {
	va, erra := version.ParseSemantic(a)
	vb, errb := version.ParseSemantic(b)
	if erra != nil || errb != nil {
		return 0, false
	}
	switch {
	case va.LessThan(vb):
		return -1, true
	case vb.LessThan(va):
		return 1, true
	}
	return 0, true
}

// parseVersion returns the major, minor and patch numbers of a version.
func parseVersion(v string) ([]int, bool) {
	p, err := version.ParseSemantic(v)
	if err != nil {
		return nil, false
	}
	return []int{int(p.Major()), int(p.Minor()), int(p.Patch())}, true
}

// retry re-issues an idempotent action whose last attempt failed or was never
// recorded, after a delay and up to a cap. It reports true when it failed the node.
func (d *decider) retry(n *v1alpha1.NodeStatus, t ActionType, what string) bool {
	last := n.LastAction
	if last == nil || last.Type != string(t) {
		d.issue(n, t)
		d.setMessage(n, what)
		d.requeue = requeueFast
		return false
	}
	if last.Rejected {
		// The node validated the configuration against its own state and
		// refused it. Repeating the same bytes cannot change that.
		d.pause(n, ReasonConfigRejected, fmt.Sprintf("the node rejected the %s: %s", what, last.Error))
		return false
	}
	if last.Acknowledged && last.Error == "" && d.since(&last.IssuedAt) < d.t.healthTimeout {
		// Accepted, not yet in effect: wait for the observation to catch up.
		d.setMessage(n, "waiting for the "+what+" to take effect")
		d.requeue = requeueFast
		return false
	}
	// A failure on the last attempt fails the node at once; only an attempt
	// that may still be running waits for the delay.
	exhausted := last.Error != "" && last.Attempt >= maxApplyAttempts
	if !exhausted && d.since(&last.IssuedAt) < applyRetryDelay {
		d.setMessage(n, what)
		d.requeue = requeueFast
		return false
	}
	if last.Attempt >= maxApplyAttempts {
		msg := fmt.Sprintf("%s did not take effect after %d attempts", what, last.Attempt)
		if last.Error != "" {
			msg += ": " + last.Error
		}
		return d.fail(n, msg)
	}
	d.issue(n, t)
	d.setMessage(n, fmt.Sprintf("%s, attempt %d of %d", what, n.LastAction.Attempt, maxApplyAttempts))
	d.requeue = requeueFast
	return false
}

// toApplying starts a try: the configuration becomes active on the node but not
// persisted, and the node reverts it by itself after the try timeout unless the
// controller commits it after verification.
func (d *decider) toApplying(n *v1alpha1.NodeStatus) bool {
	d.setPhase(n, v1alpha1.NodeApplying)
	d.setMessage(n, "trying the configuration")
	d.issue(n, ActionApplyTry)
	d.requeue = requeueFast
	return false
}

// applying waits for the tried configuration to be active. While the active
// configuration differs from the desired one no try is in effect, so issuing
// it again is safe: the earlier attempt failed, reverted, or never ran.
func (d *decider) applying(n *v1alpha1.NodeStatus) bool {
	obs, ok := d.reachable(n)
	if ok && obs.InSync {
		d.toVerifying(n)
		return true
	}
	if d.since(n.PhaseStartTime) >= d.t.healthTimeout {
		return d.fail(n, fmt.Sprintf("configuration not active %s after the try", d.t.healthTimeout))
	}
	if !ok {
		d.setMessage(n, "trying the configuration; waiting for the Talos API to answer")
		d.requeue = requeueFast
		return false
	}
	return d.retry(n, ActionApplyTry, "try")
}

func (d *decider) toCommitting(n *v1alpha1.NodeStatus) bool {
	d.setPhase(n, v1alpha1.NodeCommitting)
	d.setMessage(n, "committing the tried configuration")
	d.issue(n, ActionCommit)
	d.requeue = requeueFast
	return false
}

// committing persists the tried configuration. The node must still run it:
// if it reverted, the verified configuration is gone and committing would
// persist something that was never verified on this node.
func (d *decider) committing(n *v1alpha1.NodeStatus) bool {
	obs, ok := d.reachable(n)
	switch {
	case ok && obs.InSync && obs.PersistedInSync:
		return d.complete(n)
	case ok && !obs.InSync:
		return d.fail(n, "node reverted the tried configuration before it was committed; the try timer expired or the node rebooted")
	case d.commitDeadlinePassed(n):
		return d.fail(n, msgCommitWindowClosed)
	case d.since(n.PhaseStartTime) >= d.t.healthTimeout:
		return d.fail(n, fmt.Sprintf("commit did not persist within %s", d.t.healthTimeout))
	case !ok:
		d.setMessage(n, "committing; waiting for the Talos API to answer")
		d.requeue = requeueFast
		return false
	}
	return d.retry(n, ActionCommit, "commit")
}

// toDraining starts the disruption of a node whose gates have passed. A node
// without Kubernetes has nothing to cordon or drain and goes straight on.
func (d *decider) toDraining(n *v1alpha1.NodeStatus, obs Observation) bool {
	if d.in.Cluster.NoKubernetes {
		return d.drained(n)
	}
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

// draining drains the node, then stages. Every eviction is a disruption, so
// the reboot gates are checked before each drain step, not only before the
// reboot: an approval withdrawn or a lease lost mid-drain stops the evictions.
func (d *decider) draining(n *v1alpha1.NodeStatus) bool {
	obs, seen := d.in.Nodes[n.Name]
	if !installStarted(n, obs, seen && obs.TalosReachable) {
		if why := d.windowCutoff(n); why != "" {
			return d.returnToService(n, why)
		}
	}
	timedOut := d.since(n.PhaseStartTime) >= d.t.drainTimeout
	hold := func(msg string) bool {
		if timedOut {
			return d.fail(n, fmt.Sprintf("drain did not finish within %s: %s", d.t.drainTimeout, msg))
		}
		d.setMessage(n, "draining held: "+msg)
		d.requeue = requeueSlow
		return false
	}
	if !seen || !obs.TalosReachable {
		return hold("waiting for the Talos API to answer")
	}
	g := d.rebootGates(n, obs)
	switch g.kind {
	case gateApproval:
		return d.awaitApproval(n)
	case gatePause:
		return d.pause(n, g.reason, g.msg)
	case gateLease:
		d.action(ActionAcquireLease, "")
		return hold(g.msg)
	case gateWait:
		return hold(g.msg)
	}
	switch {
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
	return d.drained(n)
}

// drained changes what a node out of service boots next: it installs the
// Talos upgrade or stages the configuration.
func (d *decider) drained(n *v1alpha1.NodeStatus) bool {
	if u := n.Upgrade; u != nil && !u.Done {
		d.setPhase(n, v1alpha1.NodeUpgrading)
		return d.upgrading(n)
	}
	d.setPhase(n, v1alpha1.NodeStaging)
	d.setMessage(n, "staging the configuration for the next boot")
	d.issue(n, ActionApplyStaged)
	d.requeue = requeueFast
	return false
}

// staging waits until the node's persisted configuration is the desired one,
// then records the boot ID and reboots. Reading the persisted slot is what
// proves the stage landed, so a reboot never runs on an unstaged node.
func (d *decider) staging(n *v1alpha1.NodeStatus) bool {
	obs, ok := d.reachable(n)
	timedOut := d.since(n.PhaseStartTime) >= d.t.healthTimeout
	switch {
	case ok && obs.PersistedInSync:
	case timedOut:
		return d.fail(n, fmt.Sprintf("staged configuration not persisted within %s", d.t.healthTimeout))
	case !ok:
		d.setMessage(n, "staging; waiting for the Talos API to answer")
		d.requeue = requeueFast
		return false
	default:
		return d.retry(n, ActionApplyStaged, "stage")
	}
	return d.rebootStaged(n, obs, "staged", "the staged configuration")
}

// rebootStaged reboots a node whose next boot is ready, once the gates pass
// again. what names that state in messages, into what the node boots.
func (d *decider) rebootStaged(n *v1alpha1.NodeStatus, obs Observation, what, into string) bool {
	// The gates come before the cordon check: draining again evicts pods.
	g := d.rebootGates(n, obs)
	switch g.kind {
	case gateApproval:
		return d.awaitApproval(n)
	case gatePause:
		return d.pause(n, g.reason, g.msg)
	case gateLease:
		d.action(ActionAcquireLease, "")
		d.setMessage(n, what+"; "+g.msg)
		d.requeue = requeueSlow
		return false
	case gateWait:
		d.setMessage(n, what+"; "+g.msg)
		d.requeue = requeueSlow
		return false
	}
	if !obs.Unschedulable && !d.in.Cluster.NoKubernetes {
		// Uncordoned meanwhile: pods may have landed on it again.
		d.event(true, ReasonNodeDraining, fmt.Sprintf("node %s was uncordoned while %s; draining it again", n.Name, what))
		return d.toDraining(n, obs)
	}
	if obs.BootID == "" {
		// Without the boot ID the controller cannot tell that the node rebooted.
		d.setMessage(n, what+"; waiting for the node's boot ID before rebooting")
		d.requeue = requeueSlow
		return false
	}
	n.BootID = obs.BootID
	d.setPhase(n, v1alpha1.NodeRebooting)
	d.issue(n, ActionReboot)
	d.event(false, ReasonNodeRebooting, fmt.Sprintf("rebooting node %s into %s", n.Name, into))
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
		// Back through Draining rather than rebooting from here, and only once
		// the gates pass: the drain itself evicts pods, so approval, lease,
		// budget, etcd quorum and the controller node are checked before it
		// restarts, and again before the reboot.
		g := d.rebootGates(n, obs)
		switch g.kind {
		case gateApproval:
			return d.awaitApproval(n)
		case gatePause:
			return d.pause(n, g.reason, g.msg)
		case gateLease:
			d.action(ActionAcquireLease, "")
			d.setMessage(n, "the reboot never reached the node; "+g.msg+" before draining again")
			d.requeue = requeueSlow
			return false
		case gateWait:
			d.setMessage(n, "the reboot never reached the node; "+g.msg+" before draining again")
			d.requeue = requeueSlow
			return false
		}
		d.event(true, ReasonRebootReissued, fmt.Sprintf(
			"node %s still runs its pre-reboot boot and Talos never accepted the reboot; draining and checking every gate before rebooting again", n.Name))
		d.toDraining(n, obs)
		d.setMessage(n, "the reboot never reached the node; draining and checking every gate before rebooting again")
		return false
	}
	if why := d.rebootFailed(n, obs, ok); why != "" {
		return d.fail(n, why)
	}
	if d.since(n.PhaseStartTime) >= d.t.rebootTimeout {
		if ok && obs.BootID == n.BootID {
			return d.fail(n, fmt.Sprintf("node did not reboot within %s: boot ID unchanged, so the reboot failed",
				d.t.rebootTimeout))
		}
		return d.fail(n, fmt.Sprintf("node did not come back within %s after the reboot", d.t.rebootTimeout))
	}
	d.setMessage(n, "waiting for the node to come back after the reboot")
	d.requeue = requeueFast
	return false
}

// mayReissueReboot allows a second reboot only when every signal says the
// first never reached the node: Talos did not acknowledge it, the node still
// runs the boot recorded before it, it is running and healthy rather than
// shutting down, and long enough has passed for a reboot in flight to have
// shown. A reboot Talos acknowledged is never issued again.
func (d *decider) mayReissueReboot(n *v1alpha1.NodeStatus, obs Observation, reachable bool) bool {
	last := n.LastAction
	if last == nil || last.Type != string(ActionReboot) || last.Acknowledged || n.RebootCount >= maxRebootAttempts {
		return false
	}
	if !reachable || !obs.TalosHealthy || obs.BootID == "" || obs.BootID != n.BootID {
		return false
	}
	return d.since(&last.IssuedAt) >= rebootRetryDelay
}

// rebootFailed returns why a reboot failed for good before the reboot
// timeout, or "". That needs the evidence a re-issue needs, decision 12: the
// call returned an error, Talos never acknowledged it, the node still runs
// the boot recorded before it and is healthy, and the delay has passed. Once
// the re-issue is spent as well, waiting for the timeout tells no more.
func (d *decider) rebootFailed(n *v1alpha1.NodeStatus, obs Observation, reachable bool) string {
	last := n.LastAction
	if last == nil || last.Type != string(ActionReboot) || last.Acknowledged || last.Error == "" || n.RebootCount < maxRebootAttempts {
		return ""
	}
	if !reachable || !obs.TalosHealthy || obs.BootID == "" || obs.BootID != n.BootID || d.since(&last.IssuedAt) < rebootRetryDelay {
		return ""
	}
	return fmt.Sprintf("the reboot failed %d times and the node still runs the boot it had before: %s", n.RebootCount, last.Error)
}

// recovering waits for the rebooted node to run the staged configuration.
func (d *decider) recovering(n *v1alpha1.NodeStatus) bool {
	if u := n.Upgrade; u != nil && u.Installed && !u.Done {
		return d.recoverUpgrade(n)
	}
	obs, ok := d.reachable(n)
	if ok && obs.InSync && obs.TalosHealthy && d.kubeReady(obs) {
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
		why = talosProblem(obs)
	case !d.kubeReady(obs):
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

// verifying holds the node healthy for the stabilisation period, then commits
// the configuration if it is not persisted yet. A node that needed a reboot
// uses the reboot period, however it got here.
func (d *decider) verifying(n *v1alpha1.NodeStatus) bool {
	obs, seen := d.in.Nodes[n.Name]
	if seen && obs.TalosReachable && !obs.InSync && !n.RebootRequired {
		// The active configuration is gone: the node reverted its try. Waiting
		// would only let the health timeout say the same thing later.
		return d.fail(n, "node reverted the tried configuration during verification; the try timer expired or the node rebooted")
	}
	why := d.unhealthy(n, obs, seen)
	if why != "" {
		d.recordHealth(metav1.ConditionFalse, "NodeUnhealthy", n.Name+": "+why)
		n.HealthySince = nil
		if seen && obs.TalosReachable && !obs.PersistedInSync && d.commitDeadlinePassed(n) {
			return d.fail(n, msgCommitWindowClosed)
		}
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
	if d.since(n.HealthySince) < period {
		d.setMessage(n, fmt.Sprintf("healthy, stabilising for %s", period))
		d.requeue = requeueSlow
		return false
	}
	if !obs.PersistedInSync {
		if d.commitDeadlinePassed(n) {
			return d.fail(n, msgCommitWindowClosed)
		}
		return d.toCommitting(n)
	}
	return d.complete(n)
}

// talosProblem says why a node that answers is not healthy. It names the
// containers, since a mistake in one is the operator's to fix.
func talosProblem(obs Observation) string {
	if len(obs.UnhealthyContainers) > 0 {
		return "containers not healthy: " + strings.Join(obs.UnhealthyContainers, ", ")
	}
	return "Talos services not healthy"
}

func (d *decider) unhealthy(n *v1alpha1.NodeStatus, obs Observation, seen bool) string {
	switch {
	case !seen || !obs.TalosReachable:
		return "Talos API not answering"
	case !obs.InSync:
		return "active configuration differs from the desired one"
	case !obs.TalosHealthy:
		return talosProblem(obs)
	case !d.kubeReady(obs):
		return "Kubernetes node not Ready"
	case !d.in.Cluster.ChecksPassing:
		return "health checks failing: " + d.in.Cluster.ChecksMessage
	case d.controlPlane(n, obs) && !obs.EtcdHealthy:
		return "etcd member not healthy"
	case d.controlPlane(n, obs) && !obs.APIServerReady:
		return "kube-apiserver not ready on the node"
	case d.kubeStep() != "":
		return d.stepLag(n, obs)
	}
	return ""
}

func (d *decider) complete(n *v1alpha1.NodeStatus) bool {
	d.setPhase(n, v1alpha1.NodeCompleted)
	msg := fmt.Sprintf("node %s runs the configuration of revision %s", n.Name, d.st.Rollout.Revision)
	if d.kubeStep() != "" {
		// An intermediate configuration is not the revision's, so the
		// applied digest stays what it was.
		msg = fmt.Sprintf("node %s runs %s", n.Name, d.stepTarget(n))
	} else {
		n.AppliedDigest = n.DesiredDigest
	}
	n.RebootRequired = false
	n.RebootPaths = nil
	n.Changes = nil
	n.ChangeCount = 0
	n.PersistedInSync = true
	n.BootID = ""
	n.RebootCount = 0
	n.Try = nil
	n.Upgrade = nil
	n.Message = ""
	if h := d.st.Rollout.Handover; h != nil && h.Node == n.Name && h.AcceptedBy != "" {
		// The handed-over node is upgraded once.
		d.st.Rollout.Handover = nil
	}
	d.event(false, ReasonNodeCompleted, msg)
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
	// As in pause, the phase change keeps LastAction: the acknowledged dry run
	// is what lets the node pass preflight once approved. Clearing it would
	// run the dry run again every decision, each time flipping the node back
	// to Preflight and raising this event anew.
	last := n.LastAction
	kube := d.kubeStep() != ""
	what := "the change needs a reboot"
	switch u := n.Upgrade; {
	case kube:
		what = fmt.Sprintf("the Kubernetes upgrade to %s needs an approval", d.stepTarget(n))
	case u != nil && !u.Done:
		what = fmt.Sprintf("the Talos upgrade from %s to %s needs a reboot", u.From, u.To)
	}
	msg := truncate(what + "; approve rollout digest " + digest)
	used := d.usedMessage()
	if used != "" {
		msg = truncate(used)
	}
	if d.setPhase(n, v1alpha1.NodeAwaitingApproval) || (used != "" && n.Message != msg) {
		to := "reboot node " + n.Name
		if kube {
			to = "upgrade Kubernetes, starting with " + d.stepTarget(n) + " on node " + n.Name
		}
		ev := fmt.Sprintf("approve rollout digest %s in spec.rollout.approvedReboot.digest to %s", digest, to)
		if used != "" {
			ev = used
		}
		d.event(false, ReasonApprovalRequired, ev)
	}
	n.LastAction = last
	n.Message = msg
	d.requeue = 0
	return false
}

func (d *decider) pause(n *v1alpha1.NodeStatus, reason, msg string) bool {
	msg = truncate(msg)
	// The phase change must not drop LastAction: a rejected dry run is what
	// the pause reports, and clearing it would run the dry run again.
	last := n.LastAction
	if d.setPhase(n, v1alpha1.NodePaused) || n.Message != msg {
		d.event(true, reason, n.Name+": "+msg)
	}
	n.LastAction = last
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
	// gateHandover means every gate passed for the node the controller runs
	// on, and another replica is to drain it.
	gateHandover
)

type gate struct {
	kind   gateKind
	reason string
	msg    string
}

// rebootGates decides whether a node already in its drain may go on to be
// staged, upgraded or rebooted.
func (d *decider) rebootGates(n *v1alpha1.NodeStatus, obs Observation) gate {
	g := d.gates(n, obs, false)
	if g.kind == gateOK {
		g = d.claimApproval(obs)
	}
	return g
}

// preflightGates decides whether a node in Preflight may be drained: the
// reboot gates, then the upgrade window, then the approval claim. The gates
// that need a person come before the window, so the operator learns of them
// while it is still closed. The window comes before the claim and before the
// handover of the controller's own node, so neither happens for an operation
// that cannot start yet. It reports false when the window holds the node,
// which windowGate has already recorded.
func (d *decider) preflightGates(n *v1alpha1.NodeStatus, obs Observation, need time.Duration, what string) (gate, bool) {
	g := d.gates(n, obs, true)
	if g.kind == gatePause || g.kind == gateApproval {
		return g, true
	}
	if d.windowGate(n, obs, need, what) {
		return g, false
	}
	if g.kind == gateOK {
		g = d.claimApproval(obs)
	}
	return g, true
}

// gates are the reboot gates. Gates that need a person come first, so the
// operator learns of them before the cluster is otherwise ready.
func (d *decider) gates(n *v1alpha1.NodeStatus, obs Observation, handover bool) gate {
	if d.in.Policy.RebootPolicy == v1alpha1.RebootPolicyNever {
		msg := "the change needs a reboot and reboots are disabled (rebootPolicy Never)"
		if u := n.Upgrade; u != nil && !u.Done {
			msg = fmt.Sprintf("the Talos upgrade to %s needs a reboot and reboots are disabled (rebootPolicy Never)", u.To)
		}
		if len(n.RebootPaths) > 0 {
			msg += "; paths: " + strings.Join(n.RebootPaths, ", ")
		}
		return gate{kind: gatePause, reason: ReasonRebootDisabled, msg: msg}
	}
	if !d.approved() {
		return gate{kind: gateApproval}
	}
	if g, ok := d.ownNodeGate(n, handover); ok {
		return g
	}
	if d.controlPlane(n, obs) {
		switch d.in.Cluster.EtcdMembers {
		case 0:
			return gate{kind: gateWait, msg: "waiting for etcd membership to be observed"}
		case 1:
			// The controller and the Kubernetes API it runs on would go
			// down together. A cluster it reaches from outside only loses
			// its API for the reboot, which kubernetesOutage expects.
			if !d.in.Cluster.Remote {
				return gate{kind: gatePause, reason: ReasonSingleControlPlane,
					msg: "single control-plane node of the cluster the controller runs in, reboot it by hand"}
			}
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
	if g, ok := d.handoverGate(n); ok {
		return g
	}
	return gate{kind: gateOK}
}

// commonGates are the preflight checks of every path. It returns why the node
// must wait, or "". EtcdMembers and EtcdHealthyMembers count voting members
// only; the controller leaves learners out.
func (d *decider) commonGates(n *v1alpha1.NodeStatus, obs Observation, disruptive bool) string {
	c := d.in.Cluster
	if msg := d.held(); msg != "" {
		return msg
	}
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

	if c.NoKubernetes {
		return ""
	}

	member := d.controlPlane(n, obs)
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
	if m == 1 && c.Remote {
		// The only member: the cluster has no quorum while it reboots, and
		// the approval covers that. rebootGates refuses it unless the
		// controller runs outside the cluster.
		return ""
	}
	// Only a healthy voting member's absence costs a vote.
	remaining := h
	if obs.EtcdHealthy && !obs.EtcdLearner {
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
