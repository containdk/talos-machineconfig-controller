package rollout

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// standalone turns an input into one of nodes without Kubernetes: no Node
// object is ready, no etcd member exists, and the machine type is controlplane.
func standalone(in Input) Input {
	in.Cluster = ClusterObservation{NoKubernetes: true, Remote: true, ChecksPassing: true}
	for i := range in.Desired.Nodes {
		in.Desired.Nodes[i].Role = roleControlPlane
	}
	for name, o := range in.Nodes {
		o.KubeReady, o.KubernetesAbsent = false, true
		in.Nodes[name] = o
	}
	return in
}

func assertNoKubernetesActions(t *testing.T, log []string) {
	t.Helper()
	for _, l := range log {
		for _, a := range []ActionType{ActionCordon, ActionDrainStep, ActionUncordon} {
			assert.False(t, strings.HasPrefix(l, string(a)+" "), "%s emitted", l)
		}
	}
}

func TestStandaloneLiveChange(t *testing.T) {
	s := newSim(t, standalone(newInput([]DesiredNode{worker("n1")}, map[string]Observation{"n1": live()})))
	s.until(50, finished)
	assert.Equal(t, []string{"DryRun n1", "ApplyTry n1", "Commit n1"}, s.log)
}

func TestStandaloneRebootChange(t *testing.T) {
	in := standalone(newInput([]DesiredNode{worker("n1")}, map[string]Observation{"n1": needsReboot("machine.env")}))
	s := newSim(t, in)
	s.until(50, phaseIs("n1", awaitingAppr))
	assert.Equal(t, []string{"DryRun n1"}, s.log, "a reboot still needs the approval")

	s.in.ApprovedDigest = digestA
	s.until(50, finished)
	// The approval sends the node through Preflight, and its dry run, again.
	assert.Equal(t, []string{"DryRun n1", "DryRun n1", "ApplyStaged n1", "Reboot n1"}, s.log)
	assertNoKubernetesActions(t, s.log)
}

func TestStandaloneUpgrade(t *testing.T) {
	s := newSim(t, standalone(upgradeInput("n1", "n2")))
	s.until(200, finished)
	assertNoKubernetesActions(t, s.log)
	for _, name := range []string{"n1", "n2"} {
		assert.Equal(t, talosTo, s.in.Nodes[name].TalosVersion, name)
		assert.False(t, s.node(name).CordonedByController, name)
	}
	assert.Less(t, indexOf(t, s.log, "Reboot n1"), indexOf(t, s.log, "Upgrade n2"), "one node at a time")
}

func TestStandaloneGates(t *testing.T) {
	tests := []struct {
		name        string
		edit        func(in *Input)
		wantMessage string
	}{
		{
			name:        "a node that runs Kubernetes holds the rollout",
			edit:        func(in *Input) { obs(in, "n2", func(o *Observation) { o.KubernetesAbsent = false }) },
			wantMessage: "node n2 runs the kubelet or etcd",
		},
		{
			name: "a configuration that names Kubernetes images holds the rollout",
			edit: func(in *Input) {
				in.Desired.Nodes[1].Kubernetes = []ComponentVersion{{Component: ComponentKubelet, Version: "v1.37.0"}}
			},
			wantMessage: "the configuration of node n2 names Kubernetes images",
		},
		{
			name:        "an unhealthy node uses up the budget",
			edit:        func(in *Input) { in.Cluster.Unavailable = []string{"n2"} },
			wantMessage: "waiting for the disruption budget",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := standalone(newInput([]DesiredNode{worker("n1"), worker("n2")},
				map[string]Observation{"n1": needsReboot("machine.env"), "n2": healthy()}))
			in.Nodes["n2"] = func() Observation { o := in.Nodes["n2"]; o.KubernetesAbsent = true; return o }()
			in.ApprovedDigest = digestA
			tt.edit(&in)
			s := newSim(t, in)
			var d Decision
			for range 10 {
				d = s.step()
			}
			assert.Equal(t, preflight, nodePhase(d, "n1"))
			assert.Contains(t, nodeMessage(d, "n1"), tt.wantMessage)
			assert.NotContains(t, strings.Join(s.log, "\n"), "Reboot")
		})
	}
}

// A live change that leaves a container unhealthy is never committed, so the
// node reverts it when the try runs out.
func TestStandaloneUnhealthyContainerIsNotCommitted(t *testing.T) {
	s := newSim(t, standalone(newInput([]DesiredNode{worker("n1")}, map[string]Observation{"n1": live()})))
	s.until(50, phaseIs("n1", verifying))
	obs(&s.in, "n1", func(o *Observation) { o.TalosHealthy = false })
	d := s.until(100, phaseIs("n1", failed))
	assert.Contains(t, nodeMessage(d, "n1"), "not healthy")
	assert.NotContains(t, s.log, "Commit n1")
}

func TestCompareVersionsPreRelease(t *testing.T) {
	for _, tt := range []struct {
		a, b string
		want int
		ok   bool
	}{
		{"v1.15.0-rc.0", "v1.14.8", 1, true},
		{"v1.15.0", "v1.15.0-rc.0", 1, true},
		{"v1.15.0-beta.1", "v1.15.0-rc.0", -1, true},
		{"v1.15.0", "v1.15.0", 0, true},
		{"v1.15", "v1.15.0", 0, false},
	} {
		got, ok := compareVersions(tt.a, tt.b)
		assert.Equal(t, tt.ok, ok, "%s %s", tt.a, tt.b)
		assert.Equal(t, tt.want, got, "%s %s", tt.a, tt.b)
	}
	assert.Empty(t, talosStepProblem("v1.13.8", "v1.14.0-rc.0"))
}

func TestTalosProblemNamesTheContainers(t *testing.T) {
	assert.Equal(t, "Talos services not healthy", talosProblem(Observation{}))
	assert.Equal(t, "containers not healthy: db, web", talosProblem(Observation{UnhealthyContainers: []string{"db", "web"}}))
}
