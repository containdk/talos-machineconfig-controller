package rollout

import (
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
)

const (
	stepAPIServer     = v1alpha1.KubernetesStepAPIServer
	stepControllers   = v1alpha1.KubernetesStepControllerManagerScheduler
	stepKubelet       = v1alpha1.KubernetesStepKubelet
	stepConfiguration = v1alpha1.KubernetesStepConfiguration
)

var allComponents = []string{ComponentAPIServer, ComponentControllerManager, ComponentScheduler, ComponentKubelet}

func TestStepComponents(t *testing.T) {
	tests := []struct {
		step v1alpha1.KubernetesStep
		want []string
	}{
		{step: stepAPIServer, want: []string{ComponentAPIServer}},
		{step: stepControllers, want: []string{ComponentAPIServer, ComponentControllerManager, ComponentScheduler}},
		{step: stepKubelet, want: allComponents},
		{step: stepConfiguration},
		{step: ""},
	}
	for _, tt := range tests {
		t.Run(string(tt.step), func(t *testing.T) {
			assert.Equal(t, tt.want, StepComponents(tt.step))
		})
	}
}

func versionsOf(v string, components ...string) []ComponentVersion {
	out := make([]ComponentVersion, 0, len(components))
	for _, c := range components {
		out = append(out, ComponentVersion{Component: c, Version: v})
	}
	return out
}

func TestKubernetesPlan(t *testing.T) {
	cpComponents := allComponents
	tests := []struct {
		name         string
		controlPlane bool
		policy       v1alpha1.KubernetesUpgradePolicy
		desired      []ComponentVersion
		active       []ComponentVersion
		kubelet      string
		apiServer    string
		wantFirst    v1alpha1.KubernetesStep // "" for none
		wantWait     bool
		wantDown     bool
		wantSkip     bool
	}{
		{
			name:         "a control plane one minor behind starts with the API server",
			controlPlane: true,
			policy:       v1alpha1.KubernetesUpgradeController,
			desired:      versionsOf("v1.36.0", cpComponents...),
			active:       versionsOf("v1.35.0", cpComponents...),
			kubelet:      "v1.35.0",
			apiServer:    "v1.35.0",
			wantFirst:    stepAPIServer,
		},
		{
			name:      "a worker needs only the kubelet step",
			policy:    v1alpha1.KubernetesUpgradeController,
			desired:   versionsOf("v1.36.0", ComponentKubelet),
			active:    versionsOf("v1.35.0", ComponentKubelet),
			kubelet:   "v1.35.0",
			wantFirst: stepKubelet,
		},
		{
			name:         "a control plane whose API server moved needs the controllers next",
			controlPlane: true,
			policy:       v1alpha1.KubernetesUpgradeController,
			desired:      versionsOf("v1.36.0", cpComponents...),
			active: append(versionsOf("v1.36.0", ComponentAPIServer),
				versionsOf("v1.35.0", ComponentControllerManager, ComponentScheduler, ComponentKubelet)...),
			kubelet:   "v1.35.0",
			apiServer: "v1.36.0",
			wantFirst: stepControllers,
		},
		{
			name:         "a node that runs the target is in sync",
			controlPlane: true,
			policy:       v1alpha1.KubernetesUpgradeController,
			desired:      versionsOf("v1.36.0", cpComponents...),
			active:       versionsOf("v1.36.0", cpComponents...),
			kubelet:      "v1.36.0",
			apiServer:    "v1.36.0",
		},
		{
			name:      "External waits for another tool",
			policy:    v1alpha1.KubernetesUpgradeExternal,
			desired:   versionsOf("v1.36.0", ComponentKubelet),
			active:    versionsOf("v1.35.0", ComponentKubelet),
			kubelet:   "v1.35.0",
			wantWait:  true,
			wantFirst: "",
		},
		{
			name:     "External: an unregistered node is compared with its active configuration",
			policy:   v1alpha1.KubernetesUpgradeExternal,
			desired:  versionsOf("v1.36.0", ComponentKubelet),
			active:   versionsOf("v1.35.0", ComponentKubelet),
			wantWait: true,
		},
		{
			name:     "a downgrade pauses under Controller too",
			policy:   v1alpha1.KubernetesUpgradeController,
			desired:  versionsOf("v1.35.0", ComponentKubelet),
			active:   versionsOf("v1.36.0", ComponentKubelet),
			kubelet:  "v1.36.0",
			wantDown: true,
		},
		{
			name:      "a skipped minor version pauses",
			policy:    v1alpha1.KubernetesUpgradeController,
			desired:   versionsOf("v1.37.0", ComponentKubelet),
			active:    versionsOf("v1.35.0", ComponentKubelet),
			kubelet:   "v1.35.0",
			wantSkip:  true,
			wantFirst: stepKubelet,
		},
		{
			name:      "nothing known about the running version is a step that needs the approval",
			policy:    v1alpha1.KubernetesUpgradeController,
			desired:   versionsOf("v1.36.0", ComponentKubelet),
			wantFirst: stepKubelet,
		},
		{
			name:    "the active configuration lags a kubelet that already runs the version",
			policy:  v1alpha1.KubernetesUpgradeController,
			desired: versionsOf("v1.36.0", ComponentKubelet),
			kubelet: "v1.36.0",
		},
		{
			name:         "the configuration names the version, the API server has not restarted",
			controlPlane: true,
			policy:       v1alpha1.KubernetesUpgradeController,
			desired:      versionsOf("v1.36.0", ComponentAPIServer),
			active:       versionsOf("v1.36.0", ComponentAPIServer),
			apiServer:    "v1.35.0",
			wantWait:     true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dn, o := worker("n1"), live()
			if tt.controlPlane {
				dn, o = controlPlane("n1"), etcd(live())
			}
			dn.Kubernetes = tt.desired
			o.ActiveKubernetes, o.KubeletVersion, o.APIServerVersion = tt.active, tt.kubelet, tt.apiServer
			in := newInput([]DesiredNode{dn}, map[string]Observation{"n1": o})
			in.Policy.KubernetesUpgrade = tt.policy
			d := &decider{in: in, st: v1alpha1.MachineConfigSetStatus{Nodes: []v1alpha1.NodeStatus{{Name: "n1", Role: dn.Role}}}}

			p := d.kubernetesPlan(&d.st.Nodes[0], o)
			first := v1alpha1.KubernetesStep("")
			if p.first < len(kubernetesSteps) {
				first = kubernetesSteps[p.first]
			}
			assert.Equal(t, tt.wantFirst, first, "first step")
			assert.Equal(t, tt.wantWait, len(p.waits) > 0, "waits: %v", p.waits)
			assert.Equal(t, tt.wantDown, len(p.downgrades) > 0, "downgrades: %v", p.downgrades)
			assert.Equal(t, tt.wantSkip, len(p.skips) > 0, "skips: %v", p.skips)
		})
	}
}

// simConfig is a machine configuration as the simulation sees it: the
// version of each component image, and whether a change beside the versions
// has been applied.
type simConfig struct {
	versions map[string]string
	extra    bool
}

func (c simConfig) clone() simConfig {
	return simConfig{versions: maps.Clone(c.versions), extra: c.extra}
}

func (c simConfig) equal(o simConfig) bool {
	return maps.Equal(c.versions, o.versions) && c.extra == o.extra
}

type simNode struct {
	controlPlane bool
	active       simConfig
	persisted    simConfig
	desired      simConfig
	// absent is a node not installed yet: no Talos API and no Kubernetes
	// node or API server. unreachable only loses the Talos API.
	absent      bool
	unreachable bool
	// maintenance is a node in Talos maintenance mode: reset, without a
	// configuration, and running no Kubernetes component.
	maintenance bool
}

// kubeSim drives Decide against nodes whose observations follow from their two
// configuration slots, the way the controller builds them: in a Kubernetes
// step the node is compared with its active configuration with the step's
// components moved.
type kubeSim struct {
	t     *testing.T
	in    Input
	nodes map[string]*simNode
	// tries records each try as "node step".
	tries []string
	// approveOn approves the rollout digest once the rollout awaits approval.
	approveOn bool
	// approvalSeenBeforeTry is set when the rollout waited for approval
	// before any try ran.
	approvalSeenBeforeTry bool
}

func newKubeSim(t *testing.T, nodes map[string]*simNode) *kubeSim {
	var desired []DesiredNode
	for _, name := range slices.Sorted(maps.Keys(nodes)) {
		n := nodes[name]
		dn := worker(name)
		if n.controlPlane {
			dn = controlPlane(name)
		}
		for _, c := range slices.Sorted(maps.Keys(n.desired.versions)) {
			dn.Kubernetes = append(dn.Kubernetes, ComponentVersion{Component: c, Version: n.desired.versions[c]})
		}
		desired = append(desired, dn)
	}
	s := &kubeSim{t: t, nodes: nodes, in: newInput(desired, nil)}
	s.in.Policy.KubernetesUpgrade = v1alpha1.KubernetesUpgradeController
	s.in.Cluster.EtcdMembers, s.in.Cluster.EtcdHealthyMembers = 3, 3
	return s
}

func (s *kubeSim) kubeStep() v1alpha1.KubernetesStep {
	if r := s.in.Status.Rollout; r != nil && r.Phase != v1alpha1.RolloutCompleted {
		return r.KubernetesStep
	}
	return ""
}

func (s *kubeSim) target(n *simNode) simConfig {
	comps := StepComponents(s.kubeStep())
	if len(comps) == 0 {
		return n.desired
	}
	t := n.active.clone()
	for _, c := range comps {
		if v, ok := n.desired.versions[c]; ok {
			t.versions[c] = v
		}
	}
	return t
}

func (s *kubeSim) observe() {
	s.in.Nodes = map[string]Observation{}
	for name, n := range s.nodes {
		target := s.target(n)
		o := healthy()
		if n.controlPlane {
			o = etcd(o)
			o.APIServerVersion = n.active.versions[ComponentAPIServer]
		}
		o.InSync, o.PersistedInSync = n.active.equal(target), n.persisted.equal(target)
		o.KubeletVersion = n.active.versions[ComponentKubelet]
		for _, c := range slices.Sorted(maps.Keys(n.active.versions)) {
			o.ActiveKubernetes = append(o.ActiveKubernetes, ComponentVersion{Component: c, Version: n.active.versions[c]})
		}
		switch {
		case n.absent:
			o = Observation{}
		case n.maintenance:
			o = Observation{Maintenance: true}
		case n.unreachable:
			o = Observation{KubeletVersion: o.KubeletVersion, APIServerVersion: o.APIServerVersion, KubeReady: true}
		}
		s.in.Nodes[name] = o
	}
}

func (s *kubeSim) execute(d Decision) {
	for _, a := range d.Actions {
		n := s.nodes[a.Node]
		switch a.Type {
		case ActionApplyTry:
			n.active = s.target(n)
			s.tries = append(s.tries, fmt.Sprintf("%s %s", a.Node, s.kubeStep()))
			s.checkSkew()
		case ActionCommit:
			n.persisted = n.active.clone()
		case ActionAcquireLease:
			s.in.Cluster.HoldsLease = true
		case ActionReleaseLease:
			s.in.Cluster.HoldsLease = false
		}
	}
}

// checkSkew asserts the skew policy: no kubelet, controller manager or
// scheduler newer than any API server.
func (s *kubeSim) checkSkew() {
	oldest := ""
	for _, n := range s.nodes {
		if v := n.active.versions[ComponentAPIServer]; n.controlPlane && !n.absent && !n.maintenance && (oldest == "" || less(v, oldest)) {
			oldest = v
		}
	}
	for name, n := range s.nodes {
		for _, c := range []string{ComponentKubelet, ComponentControllerManager, ComponentScheduler} {
			if v, ok := n.active.versions[c]; ok {
				assert.False(s.t, less(oldest, v), "after tries %v: %s on %s runs %s, newer than an API server on %s", s.tries, c, name, v, oldest)
			}
		}
	}
}

func less(a, b string) bool {
	c, ok := compareVersions(a, b)
	return ok && c < 0
}

// run decides until the rollout completes or rounds run out, and returns the
// last decision.
func (s *kubeSim) run(rounds int) Decision {
	var d Decision
	for range rounds {
		s.observe()
		d = Decide(s.in)
		s.in.Status = *d.Status.DeepCopy()
		ackDryRuns(&s.in.Status)
		s.execute(d)
		if r := s.in.Status.Rollout; r != nil {
			if r.Phase == v1alpha1.RolloutCompleted {
				return d
			}
			if r.Phase == v1alpha1.RolloutAwaitingApproval {
				if len(s.tries) == 0 {
					s.approvalSeenBeforeTry = true
				}
				if s.approveOn {
					s.in.ApprovedDigest = r.Digest
				}
			}
		}
		s.in.Now = s.in.Now.Add(20 * time.Second)
	}
	return d
}

func cfg(v string, extra bool, components ...string) simConfig {
	c := simConfig{versions: map[string]string{}, extra: extra}
	for _, comp := range components {
		c.versions[comp] = v
	}
	return c
}

// threeControlPlanes is a cluster on v1.35.0 whose configuration names
// v1.36.0. w1 also has a live change beside the version.
func threeControlPlanes() map[string]*simNode {
	nodes := map[string]*simNode{}
	for _, name := range []string{"cp1", "cp2", "cp3"} {
		nodes[name] = &simNode{
			controlPlane: true,
			active:       cfg("v1.35.0", false, allComponents...),
			persisted:    cfg("v1.35.0", false, allComponents...),
			desired:      cfg("v1.36.0", false, allComponents...),
		}
	}
	for _, name := range []string{"w1", "w2"} {
		nodes[name] = &simNode{
			active:    cfg("v1.35.0", false, ComponentKubelet),
			persisted: cfg("v1.35.0", false, ComponentKubelet),
			desired:   cfg("v1.36.0", name == "w1", ComponentKubelet),
		}
	}
	return nodes
}

func TestKubernetesUpgradeOrder(t *testing.T) {
	s := newKubeSim(t, threeControlPlanes())
	s.approveOn = true
	d := s.run(400)

	require.NotNil(t, d.Status.Rollout)
	require.Equal(t, v1alpha1.RolloutCompleted, d.Status.Rollout.Phase, d.Status.Rollout.Message)
	assert.True(t, s.approvalSeenBeforeTry, "nothing is tried before the approval")
	assert.Equal(t, []string{
		"cp1 APIServer", "cp2 APIServer", "cp3 APIServer",
		"cp1 ControllerManagerScheduler", "cp2 ControllerManagerScheduler", "cp3 ControllerManagerScheduler",
		"cp1 Kubelet", "cp2 Kubelet", "cp3 Kubelet", "w1 Kubelet", "w2 Kubelet",
		"w1 Configuration",
	}, s.tries)
	for name, n := range s.nodes {
		assert.True(t, n.active.equal(n.desired), name)
		assert.True(t, n.persisted.equal(n.desired), name)
	}
	assert.Equal(t, digestA, d.Status.LastAppliedDigest)
}

func TestKubernetesUpgradeWaitsForApproval(t *testing.T) {
	s := newKubeSim(t, threeControlPlanes())
	d := s.run(10)

	assert.Empty(t, s.tries, "nothing changes until the digest is approved")
	require.NotNil(t, d.Status.Rollout)
	assert.Equal(t, v1alpha1.RolloutAwaitingApproval, d.Status.Rollout.Phase)
	assert.Equal(t, stepAPIServer, d.Status.Rollout.KubernetesStep)
	c := meta.FindStatusCondition(d.Status.Conditions, v1alpha1.ConditionApprovalRequired)
	require.NotNil(t, c)
	assert.Equal(t, condTrue, c.Status)
	assert.Contains(t, c.Message, "approve rollout digest "+digestA)
	assert.Contains(t, c.Message, "upgrade Kubernetes")
	assert.Contains(t, node(t, d, "cp1").Message, "kube-apiserver v1.36.0")

	t.Run("rebootPolicy Never does not stop it", func(t *testing.T) {
		s := newKubeSim(t, threeControlPlanes())
		s.in.Policy.RebootPolicy = v1alpha1.RebootPolicyNever
		s.approveOn = true
		d := s.run(400)
		assert.Equal(t, v1alpha1.RolloutCompleted, d.Status.Rollout.Phase, d.Status.Rollout.Message)
	})
}

func TestKubernetesUpgradeSkipsStepsNoNodeNeeds(t *testing.T) {
	nodes := threeControlPlanes()
	for _, n := range nodes {
		if n.controlPlane {
			// tuppr, or an earlier rollout, moved the control plane already.
			n.active.versions[ComponentAPIServer] = "v1.36.0"
			n.persisted = n.active.clone()
			n.active.versions[ComponentControllerManager] = "v1.36.0"
			n.active.versions[ComponentScheduler] = "v1.36.0"
			n.persisted = n.active.clone()
		}
	}
	s := newKubeSim(t, nodes)
	s.approveOn = true
	d := s.run(300)

	require.Equal(t, v1alpha1.RolloutCompleted, d.Status.Rollout.Phase, d.Status.Rollout.Message)
	assert.Equal(t, []string{"cp1 Kubelet", "cp2 Kubelet", "cp3 Kubelet", "w1 Kubelet", "w2 Kubelet", "w1 Configuration"}, s.tries)
}

func TestKubernetesUpgradeHoldsClientsBehindAnAPIServer(t *testing.T) {
	// A control plane reports an older API server than its configuration
	// names, as when its static pod has not restarted.
	s := newKubeSim(t, threeControlPlanes())
	s.in.Status.Rollout = &v1alpha1.RolloutStatus{Revision: "rev-1", Digest: digestA, Phase: progressing, KubernetesStep: stepKubelet}
	s.in.ApprovedDigest = digestA
	s.in.Cluster.HoldsLease = true
	for _, n := range s.nodes {
		if n.controlPlane {
			for _, c := range []string{ComponentAPIServer, ComponentControllerManager, ComponentScheduler} {
				n.active.versions[c] = "v1.36.0"
			}
			n.persisted = n.active.clone()
		}
	}
	for _, name := range []string{"cp1", "cp2", "cp3", "w1", "w2"} {
		s.in.Status.Nodes = append(s.in.Status.Nodes, v1alpha1.NodeStatus{Name: name, Phase: pending})
	}
	s.observe()
	obs(&s.in, "cp3", func(o *Observation) { o.APIServerVersion = "v1.35.0" })
	d := Decide(s.in)
	assert.Empty(t, d.Actions)
	assert.Contains(t, node(t, d, "cp1").Message, "waiting for every API server to run v1.36.0 or newer before kubelet moves: cp3 v1.35.0")
}

func TestKubernetesUpgradeVerifiesTheNewVersionRuns(t *testing.T) {
	s := newKubeSim(t, threeControlPlanes())
	s.approveOn = true
	// Run until cp1 tried the API server step.
	for range 50 {
		s.run(1)
		if len(s.tries) > 0 {
			break
		}
	}
	require.Equal(t, []string{"cp1 APIServer"}, s.tries)
	s.observe()
	obs(&s.in, "cp1", func(o *Observation) { o.APIServerVersion = "v1.35.0" })
	s.in.Now = s.in.Now.Add(time.Minute)
	d := Decide(s.in)
	assert.Equal(t, verifying, node(t, d, "cp1").Phase)
	assert.Contains(t, node(t, d, "cp1").Message, "kube-apiserver runs v1.35.0, waiting for v1.36.0")
}

func TestKubernetesUpgradeJoinsAnEarlierStep(t *testing.T) {
	t.Run("a node not installed when the rollout started", func(t *testing.T) {
		nodes := threeControlPlanes()
		nodes["cp3"].absent = true
		s := newKubeSim(t, nodes)
		s.approveOn = true
		for range 100 {
			s.run(1)
			if slices.Contains(s.tries, "cp1 ControllerManagerScheduler") {
				break
			}
		}
		require.Contains(t, s.tries, "cp1 ControllerManagerScheduler")
		assert.Equal(t, awaitingNode, node(t, Decision{Status: s.in.Status}, "cp3").Phase)

		// It joins with the old API server; every node goes through the API
		// server step again before anything moves past it.
		nodes["cp3"].absent = false
		joined := len(s.tries)
		d := s.run(400)
		require.Equal(t, v1alpha1.RolloutCompleted, d.Status.Rollout.Phase, d.Status.Rollout.Message)
		assert.Equal(t, "cp3 APIServer", s.tries[joined])
		assert.Less(t, slices.Index(s.tries, "cp3 APIServer"), slices.Index(s.tries, "cp2 ControllerManagerScheduler"))
	})
	t.Run("a node unreachable during a step holds the step", func(t *testing.T) {
		nodes := threeControlPlanes()
		s := newKubeSim(t, nodes)
		s.approveOn = true
		for range 100 {
			s.run(1)
			if slices.Contains(s.tries, "cp2 APIServer") {
				break
			}
		}
		nodes["cp3"].unreachable = true
		s.run(30)
		assert.Equal(t, []string{"cp1 APIServer", "cp2 APIServer"}, s.tries)
		assert.Equal(t, stepAPIServer, s.in.Status.Rollout.KubernetesStep)

		nodes["cp3"].unreachable = false
		d := s.run(400)
		require.Equal(t, v1alpha1.RolloutCompleted, d.Status.Rollout.Phase, d.Status.Rollout.Message)
		assert.Equal(t, "cp3 APIServer", s.tries[2])
	})
}

func TestKubernetesUpgradePauses(t *testing.T) {
	t.Run("a downgrade", func(t *testing.T) {
		nodes := threeControlPlanes()
		nodes["w2"].desired.versions[ComponentKubelet] = "v1.34.0"
		s := newKubeSim(t, nodes)
		s.approveOn = true
		d := s.run(400)
		assert.Equal(t, v1alpha1.RolloutPaused, d.Status.Rollout.Phase)
		assert.Equal(t, ReasonKubernetesDowngrade, cond(t, d, v1alpha1.ConditionStalled).Reason)
		assert.Equal(t, paused, node(t, d, "w2").Phase)
	})
	t.Run("a skipped minor version", func(t *testing.T) {
		nodes := threeControlPlanes()
		for _, n := range nodes {
			for c := range n.desired.versions {
				n.desired.versions[c] = "v1.37.0"
			}
		}
		s := newKubeSim(t, nodes)
		s.approveOn = true
		d := s.run(20)
		assert.Empty(t, s.tries)
		assert.Equal(t, ReasonKubernetesVersionSkip, cond(t, d, v1alpha1.ConditionStalled).Reason)
	})
	t.Run("a Talos upgrade in the same rollout", func(t *testing.T) {
		s := newKubeSim(t, threeControlPlanes())
		s.approveOn = true
		s.in.Policy.TalosUpgrade = v1alpha1.TalosUpgradeController
		for i := range s.in.Desired.Nodes {
			s.in.Desired.Nodes[i].TalosVersion = "v1.14.7"
		}
		s.observe()
		for name := range s.nodes {
			obs(&s.in, name, func(o *Observation) { o.TalosVersion = "v1.14.5" })
		}
		d := Decide(s.in)
		s.in.Status = d.Status
		assert.Empty(t, d.Status.Rollout.KubernetesStep, "no step is planned")
		d = Decide(s.in)
		assert.Equal(t, ReasonKubernetesWithTalos, cond(t, d, v1alpha1.ConditionStalled).Reason)
		assert.Equal(t, acts(), d.Actions)
	})
	t.Run("an intermediate configuration that cannot be built", func(t *testing.T) {
		s := newKubeSim(t, threeControlPlanes())
		s.run(1)
		require.Equal(t, stepAPIServer, s.in.Status.Rollout.KubernetesStep)
		s.observe()
		obs(&s.in, "cp1", func(o *Observation) {
			o.StepError = "kube-apiserver: no document"
			o.InSync, o.PersistedInSync = false, false
		})
		d := Decide(s.in)
		assert.Equal(t, paused, node(t, d, "cp1").Phase)
		assert.Equal(t, ReasonIntermediateConfig, cond(t, d, v1alpha1.ConditionStalled).Reason)
		assert.Empty(t, d.Actions)
	})
}

func TestExternalKubernetesUpgradeStillWaits(t *testing.T) {
	s := newKubeSim(t, threeControlPlanes())
	s.in.Policy.KubernetesUpgrade = v1alpha1.KubernetesUpgradeExternal
	s.approveOn = true
	d := s.run(10)
	assert.Empty(t, s.tries)
	assert.Empty(t, d.Status.Rollout.KubernetesStep)
	assert.Contains(t, d.Status.Rollout.Message, "waiting for the Kubernetes upgrade")
}
