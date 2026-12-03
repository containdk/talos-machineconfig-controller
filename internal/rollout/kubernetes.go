package rollout

import (
	"fmt"
	"slices"
	"strings"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
)

// kubernetesSteps are the steps of a Kubernetes upgrade in the order the
// version skew policy allows: no kube-controller-manager, kube-scheduler or
// kubelet may be newer than an API server it talks to, so every API server
// moves first, then the controllers, then the kubelets.
var kubernetesSteps = []v1alpha1.KubernetesStep{
	v1alpha1.KubernetesStepAPIServer,
	v1alpha1.KubernetesStepControllerManagerScheduler,
	v1alpha1.KubernetesStepKubelet,
}

// stepComponents lists the components each step moves.
var stepComponents = map[v1alpha1.KubernetesStep][]string{
	v1alpha1.KubernetesStepAPIServer:                  {ComponentAPIServer},
	v1alpha1.KubernetesStepControllerManagerScheduler: {ComponentControllerManager, ComponentScheduler},
	v1alpha1.KubernetesStepKubelet:                    {ComponentKubelet},
}

// StepComponents returns the components the intermediate configuration of a
// step moves to their desired images: the step's own and those of every
// earlier step. It returns nil for Configuration and for no step, whose
// target is the desired configuration itself.
func StepComponents(s v1alpha1.KubernetesStep) []string {
	var out []string
	for _, k := range kubernetesSteps {
		out = append(out, stepComponents[k]...)
		if k == s {
			return out
		}
	}
	return nil
}

// stepIndex orders steps. Configuration and no step come after every
// Kubernetes step.
func stepIndex(s v1alpha1.KubernetesStep) int {
	if i := slices.Index(kubernetesSteps, s); i >= 0 {
		return i
	}
	return len(kubernetesSteps)
}

func componentStep(component string) int {
	for i, s := range kubernetesSteps {
		if slices.Contains(stepComponents[s], component) {
			return i
		}
	}
	return len(kubernetesSteps)
}

// kubeStep returns the Kubernetes step the active rollout is in, or "" when
// it is in none, including Configuration.
func (d *decider) kubeStep() v1alpha1.KubernetesStep {
	r := d.st.Rollout
	if r == nil || stepIndex(r.KubernetesStep) == len(kubernetesSteps) {
		return ""
	}
	return r.KubernetesStep
}

func (d *decider) kubernetesController() bool {
	return d.in.Policy.KubernetesUpgrade == v1alpha1.KubernetesUpgradeController
}

// kubePlan is what a node's Kubernetes versions ask of the rollout.
type kubePlan struct {
	// downgrades pause the node: the configuration names an older version
	// than the node runs, or drops a version the node names.
	downgrades []string
	// skips pause the node under kubernetesUpgrade Controller: the
	// configuration names a version more than one minor release ahead.
	skips []string
	// waits hold the node in Preflight until a component runs the version
	// the configuration names.
	waits []string
	// first is the index of the earliest step the node needs, or
	// len(kubernetesSteps) for none. Only kubernetesUpgrade Controller plans
	// steps.
	first int
}

// kubernetesPlan compares the Kubernetes versions the configuration names
// with what the node runs.
//
// With kubernetesUpgrade External, another tool such as tuppr's
// KubernetesUpgrade rewrites the images on the nodes outside Git, so a newer
// version in Git waits for it and an older one would downgrade the component
// as a live change. With Controller, a version the node's active
// configuration does not name yet is planned as a step of this rollout's
// own upgrade, see kubernetesPreflight.
//
// The version a component runs is the one Kubernetes reports: the kubelet's
// from its Node, the control plane's from the node's own kube-apiserver pod.
// When Kubernetes reports none, the version the node's active configuration
// names stands in, so a version change between Git and the node never
// reaches the live path unordered. With neither known nothing holds, as for
// Talos. The Kubernetes API that reports versions also lists tuppr's
// upgrades, and a failed listing holds the cluster.
//
// A configuration that names no image runs Talos's default for the node's
// Talos release, which nothing here can know. That holds nothing, unless the
// node's active configuration names a version, as upgrade-k8s writes one:
// dropping it would replace the upgraded image with the default, so it
// counts as a downgrade. An image without a version tag is treated the same.
func (d *decider) kubernetesPlan(n *v1alpha1.NodeStatus, obs Observation) kubePlan {
	p := kubePlan{first: len(kubernetesSteps)}
	controller := d.kubernetesController()
	desired := d.desiredNode(n.Name).Kubernetes
	for _, active := range obs.ActiveKubernetes {
		named := slices.ContainsFunc(desired, func(cv ComponentVersion) bool { return cv.Component == active.Component })
		if !named && active.Version != "" {
			p.downgrades = append(p.downgrades, fmt.Sprintf("the configuration names no %s version and the node's active configuration names %s", active.Component, active.Version))
		}
	}
	for _, cv := range desired {
		if cv.Version == "" {
			continue
		}
		// talosctl upgrade-k8s moves the three control-plane components to
		// one version, and the API server is the one Kubernetes reports. The
		// controller's own upgrade moves them apart, so whether a step is
		// needed is read from the active configuration instead.
		running, what, own := obs.APIServerVersion, "the API server runs", ""
		switch cv.Component {
		case ComponentKubelet:
			running, what, own = obs.KubeletVersion, "the kubelet runs", obs.KubeletVersion
		case ComponentAPIServer:
			own = obs.APIServerVersion
		}
		active := activeVersion(obs, cv.Component)
		if running == "" && active != "" {
			running, what = active, "the node's active configuration names"
		}
		step := controller && cv.Version != active && cv.Version != own
		cmp, ok := compareVersions(cv.Version, running)
		if step && (running == "" || (ok && cmp >= 0)) {
			p.first = min(p.first, componentStep(cv.Component))
		}
		if running == "" || cv.Version == running {
			continue
		}
		switch {
		case !ok:
			// Versions that cannot be ordered may be a downgrade.
			p.downgrades = append(p.downgrades, fmt.Sprintf("the configuration names %s %s and %s %s, which cannot be ordered", cv.Component, cv.Version, what, running))
		case cmp < 0:
			p.downgrades = append(p.downgrades, fmt.Sprintf("the configuration names %s %s and %s %s", cv.Component, cv.Version, what, running))
		case controller && skipsMinor(cv.Version, running):
			p.skips = append(p.skips, fmt.Sprintf("the configuration names %s %s and %s %s", cv.Component, cv.Version, what, running))
		case !step:
			p.waits = append(p.waits, fmt.Sprintf("%s %s and %s %s", cv.Component, cv.Version, what, running))
		}
	}
	return p
}

func (p kubePlan) downgradeMessage() string {
	return strings.Join(p.downgrades, "; ") + "; applying it could downgrade Kubernetes, name the node's version or a newer one in Git"
}

func (p kubePlan) skipMessage() string {
	return strings.Join(p.skips, "; ") + "; Kubernetes is upgraded one minor version at a time, name the next minor version in Git first"
}

func (p kubePlan) waitMessage() string {
	return "the configuration names " + strings.Join(p.waits, "; ") + "; waiting for the Kubernetes upgrade"
}

func activeVersion(obs Observation, component string) string {
	for _, cv := range obs.ActiveKubernetes {
		if cv.Component == component {
			return cv.Version
		}
	}
	return ""
}

// skipsMinor reports whether want is more than one minor release ahead of
// have, or in another major release. The skew policy supports upgrading the
// API server one minor version at a time only.
func skipsMinor(want, have string) bool {
	w, okw := parseVersion(want)
	h, okh := parseVersion(have)
	if !okw || !okh {
		return false
	}
	return w[0] != h[0] || w[1] > h[1]+1
}

// upgradesBoth reports whether the rollout would upgrade Talos and
// Kubernetes at once. The two are not interleaved: a Talos upgrade reboots
// its node into a release whose default images may differ, and a Kubernetes
// step on a node that waits for its Talos upgrade would block the steps of
// every other node.
func (d *decider) upgradesBoth() bool {
	if !d.kubernetesController() {
		return false
	}
	talos, kube := false, false
	for i := range d.st.Nodes {
		n := &d.st.Nodes[i]
		obs, ok := d.reachable(n)
		if !ok || outOfRollout(n) {
			continue
		}
		if plan, _ := d.versionPlan(n, obs); plan == versionUpgrade {
			talos = true
		}
		if d.kubernetesPlan(n, obs).first < len(kubernetesSteps) {
			kube = true
		}
	}
	return talos && kube
}

const msgUpgradesBoth = "the configuration changes both the Talos and the Kubernetes version; roll out the Talos upgrade in one revision and the Kubernetes upgrade in a later one"

// outOfRollout reports whether a node takes no part in the rollout's
// Kubernetes steps: it is held, or in maintenance mode.
func outOfRollout(n *v1alpha1.NodeStatus) bool {
	return n.Phase == v1alpha1.NodeHeld || n.Phase == v1alpha1.NodeMaintenance
}

// firstStep returns the earliest Kubernetes step a reachable node needs after
// the given index, or Configuration when none does.
func (d *decider) firstStep(after int) v1alpha1.KubernetesStep {
	first := len(kubernetesSteps)
	for i := range d.st.Nodes {
		n := &d.st.Nodes[i]
		obs, ok := d.reachable(n)
		if !ok || outOfRollout(n) {
			continue
		}
		if f := d.kubernetesPlan(n, obs).first; f > after {
			first = min(first, f)
		}
	}
	if first == len(kubernetesSteps) {
		return v1alpha1.KubernetesStepConfiguration
	}
	return kubernetesSteps[first]
}

// lateStep returns an earlier Kubernetes step than the rollout is in that a
// pending node needs, such as a control plane installed after the API server
// step, or "". It waits while any node is past Preflight, so a node is never
// sent back mid-change; a node in Preflight may be waiting for exactly this
// node, see skewGuard.
func (d *decider) lateStep() v1alpha1.KubernetesStep {
	cur := stepIndex(d.st.Rollout.KubernetesStep)
	if d.st.Rollout.KubernetesStep == "" {
		return ""
	}
	first := cur
	for i := range d.st.Nodes {
		n := &d.st.Nodes[i]
		switch n.Phase {
		case v1alpha1.NodePending:
			if obs, ok := d.reachable(n); ok {
				first = min(first, d.kubernetesPlan(n, obs).first)
			}
		case v1alpha1.NodePreflight, v1alpha1.NodeAwaitingApproval:
		default:
			if !d.terminal(n) {
				return ""
			}
		}
	}
	if first == cur {
		return ""
	}
	return kubernetesSteps[first]
}

// startStep moves the rollout to a step and sends every node back to Pending.
// A node the step changes nothing on passes it at once, see preflight. No
// node action may run in this decision: the controller observed the nodes
// against the intermediate configurations of the previous step.
func (d *decider) startStep(s v1alpha1.KubernetesStep) {
	r := d.st.Rollout
	r.KubernetesStep = s
	for i := range d.st.Nodes {
		n := &d.st.Nodes[i]
		if n.Phase == v1alpha1.NodeAwaitingNode || outOfRollout(n) {
			continue
		}
		d.setPhase(n, v1alpha1.NodePending)
		d.setMessage(n, "")
	}
	r.CurrentNode = ""
	r.Phase = v1alpha1.RolloutProgressing
	r.Message = stepMessage(s)
	d.event(false, ReasonKubernetesStep, r.Message)
	d.requeue = requeueFast
}

func stepMessage(s v1alpha1.KubernetesStep) string {
	if s == v1alpha1.KubernetesStepConfiguration {
		return "Kubernetes upgraded; applying the rest of the configuration"
	}
	return fmt.Sprintf("Kubernetes upgrade: moving %s on each node", strings.Join(stepComponents[s], " and "))
}

// kubernetesPreflight takes a node of a Kubernetes step to its try. The
// intermediate configuration changes only component images, so the step is a
// live apply; it needs the rollout's approval all the same, since it
// upgrades Kubernetes.
func (d *decider) kubernetesPreflight(n *v1alpha1.NodeStatus, obs Observation, kp kubePlan) bool {
	s := d.kubeStep()
	if obs.NeedsReboot {
		// The intermediate configuration changes only images, which Talos
		// applies live. A reboot-class path means it changed something else.
		return d.pause(n, ReasonIntermediateConfig, fmt.Sprintf("the intermediate configuration of the %s step needs a reboot: %s", s, strings.Join(obs.RebootPaths, ", ")))
	}
	if len(kp.waits) > 0 {
		return d.waitPreflight(n, kp.waitMessage())
	}
	if msg := d.skewGuard(n); msg != "" {
		return d.waitPreflight(n, msg)
	}
	if done := d.dryRun(n); !done {
		return false
	}
	if !d.approved() {
		return d.awaitApproval(n)
	}
	// A step restarts a component, and is bounded by the try's timeout.
	if d.windowGate(n, obs, d.t.tryTimeout, fmt.Sprintf("the %s step on %s", s, n.Name)) {
		return false
	}
	if msg := d.commonGates(n, obs, false); msg != "" {
		return d.waitPreflight(n, msg)
	}
	if !d.in.Cluster.HoldsLease {
		// A component restart on a control plane is a disruption another set
		// of the cluster must not overlap with.
		d.action(ActionAcquireLease, "")
		return d.waitPreflight(n, "waiting for the cluster's disruption lease")
	}
	if g := d.claimApproval(obs); g.kind == gatePause {
		return d.pause(n, g.reason, g.msg)
	}
	return d.toApplying(n)
}

// skewGuard returns why a node must not yet move a component past the API
// servers, or "". The step order already ensures it; this checks it against
// what the control planes report, so a control plane the API server step
// could not reach holds every client instead of being overtaken.
func (d *decider) skewGuard(n *v1alpha1.NodeStatus) string {
	s := d.kubeStep()
	if s == v1alpha1.KubernetesStepAPIServer {
		return ""
	}
	want := ""
	for _, cv := range d.desiredNode(n.Name).Kubernetes {
		if slices.Contains(stepComponents[s], cv.Component) && cv.Version != "" {
			if c, ok := compareVersions(cv.Version, want); want == "" || !ok || c > 0 {
				want = cv.Version
			}
		}
	}
	if want == "" {
		return ""
	}
	var behind []string
	for i := range d.st.Nodes {
		m := &d.st.Nodes[i]
		obs := d.in.Nodes[m.Name]
		// A control plane in maintenance mode runs no API server, like one
		// not yet installed. A held control plane is not skipped: while it
		// runs an older API server, nothing may move past it.
		if !isControlPlane(m, obs) || m.Phase == v1alpha1.NodeAwaitingNode || m.Phase == v1alpha1.NodeMaintenance {
			continue
		}
		switch c, ok := compareVersions(obs.APIServerVersion, want); {
		case obs.APIServerVersion == "":
			behind = append(behind, m.Name+" unknown")
		case !ok || c < 0:
			behind = append(behind, m.Name+" "+obs.APIServerVersion)
		}
	}
	if len(behind) == 0 {
		return ""
	}
	return fmt.Sprintf("waiting for every API server to run %s or newer before %s moves: %s",
		want, strings.Join(stepComponents[s], " and "), strings.Join(behind, ", "))
}

// stepLag returns why a node verified in a Kubernetes step does not run the
// step's components at the desired version yet, or "". Only the API server
// and the kubelet report a version.
func (d *decider) stepLag(n *v1alpha1.NodeStatus, obs Observation) string {
	s := d.kubeStep()
	for _, cv := range d.desiredNode(n.Name).Kubernetes {
		if cv.Version == "" || !slices.Contains(stepComponents[s], cv.Component) {
			continue
		}
		running := ""
		switch {
		case cv.Component == ComponentKubelet:
			running = obs.KubeletVersion
		case cv.Component == ComponentAPIServer && isControlPlane(n, obs):
			running = obs.APIServerVersion
		default:
			continue
		}
		if running != cv.Version {
			if running == "" {
				running = "an unknown version"
			}
			return fmt.Sprintf("%s runs %s, waiting for %s", cv.Component, running, cv.Version)
		}
	}
	return ""
}

// stepTarget describes the change of the current Kubernetes step on a node
// for messages, such as "kube-apiserver v1.36.0".
func (d *decider) stepTarget(n *v1alpha1.NodeStatus) string {
	var parts []string
	for _, cv := range d.desiredNode(n.Name).Kubernetes {
		if cv.Version != "" && slices.Contains(stepComponents[d.kubeStep()], cv.Component) {
			parts = append(parts, cv.Component+" "+cv.Version)
		}
	}
	if len(parts) == 0 {
		return "Kubernetes"
	}
	return strings.Join(parts, " and ")
}
