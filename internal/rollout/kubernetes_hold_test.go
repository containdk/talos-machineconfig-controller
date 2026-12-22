package rollout

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
)

func TestKubernetesHold(t *testing.T) {
	kubelet := func(v string) ComponentVersion { return ComponentVersion{Component: ComponentKubelet, Version: v} }
	apiServer := func(v string) ComponentVersion { return ComponentVersion{Component: ComponentAPIServer, Version: v} }
	scheduler := func(v string) ComponentVersion { return ComponentVersion{Component: ComponentScheduler, Version: v} }

	tests := []struct {
		name         string
		controlPlane bool
		desired      []ComponentVersion
		kubelet      string
		apiServer    string
		// active is what the node's active configuration names.
		active []ComponentVersion
		// wantPhase is Preflight with no action for a wait, Paused for a
		// downgrade, and empty when the node goes on to its dry run.
		wantPhase   v1alpha1.NodePhase
		wantMessage string
	}{
		{
			name:        "an image the node names and the configuration drops could downgrade",
			active:      []ComponentVersion{kubelet("v1.35.0")},
			kubelet:     "v1.35.0",
			wantPhase:   paused,
			wantMessage: "the configuration names no kubelet version and the node's active configuration names v1.35.0; applying it could downgrade Kubernetes",
		},
		{
			name:    "neither names an image",
			kubelet: "v1.35.0",
		},
		{
			name:    "both name the same image",
			desired: []ComponentVersion{kubelet("v1.35.0")},
			active:  []ComponentVersion{kubelet("v1.34.2")},
			kubelet: "v1.35.0",
		},
		{
			name:         "a dropped control-plane image on a control plane",
			controlPlane: true,
			desired:      []ComponentVersion{kubelet("v1.35.0"), apiServer("v1.35.0")},
			active:       []ComponentVersion{kubelet("v1.35.0"), apiServer("v1.35.0"), scheduler("v1.35.0")},
			kubelet:      "v1.35.0",
			apiServer:    "v1.35.0",
			wantPhase:    paused,
			wantMessage:  "the configuration names no kube-scheduler version",
		},
		{
			name:        "kubelet newer in the configuration waits for the upgrade",
			desired:     []ComponentVersion{kubelet("v1.35.0")},
			kubelet:     "v1.34.2",
			wantPhase:   preflight,
			wantMessage: "the configuration names kubelet v1.35.0 and the kubelet runs v1.34.2; waiting for the Kubernetes upgrade",
		},
		{
			name:        "kubelet older in the configuration is a downgrade",
			desired:     []ComponentVersion{kubelet("v1.34.2")},
			kubelet:     "v1.35.0",
			wantPhase:   paused,
			wantMessage: "the configuration names kubelet v1.34.2 and the kubelet runs v1.35.0; applying it could downgrade Kubernetes, name the node's version or a newer one in Git",
		},
		{
			name:    "same kubelet version",
			desired: []ComponentVersion{kubelet("v1.35.0")},
			kubelet: "v1.35.0",
		},
		{
			name:    "configuration names no kubelet image",
			kubelet: "v1.35.0",
		},
		{
			name:    "kubelet version unknown",
			desired: []ComponentVersion{kubelet("v1.35.0")},
		},
		{
			name:        "versions order numerically, not as strings",
			desired:     []ComponentVersion{kubelet("v1.10.0")},
			kubelet:     "v1.9.3",
			wantPhase:   preflight,
			wantMessage: "waiting for the Kubernetes upgrade",
		},
		{
			name:        "a patch release behind is a downgrade",
			desired:     []ComponentVersion{kubelet("v1.35.0")},
			kubelet:     "v1.35.1",
			wantPhase:   paused,
			wantMessage: "could downgrade Kubernetes",
		},
		{
			name:        "a version that cannot be ordered is treated as a downgrade",
			desired:     []ComponentVersion{kubelet("v1.35.0")},
			kubelet:     "v1.35",
			wantPhase:   paused,
			wantMessage: "cannot be ordered",
		},
		{
			name:         "API server image newer than the API server runs waits",
			controlPlane: true,
			desired:      []ComponentVersion{kubelet("v1.35.0"), apiServer("v1.35.0")},
			kubelet:      "v1.35.0",
			apiServer:    "v1.34.2",
			wantPhase:    preflight,
			wantMessage:  "the configuration names kube-apiserver v1.35.0 and the API server runs v1.34.2; waiting for the Kubernetes upgrade",
		},
		{
			name:         "scheduler image older than the API server runs is a downgrade",
			controlPlane: true,
			desired:      []ComponentVersion{apiServer("v1.35.0"), scheduler("v1.34.2")},
			apiServer:    "v1.35.0",
			wantPhase:    paused,
			wantMessage:  "the configuration names kube-scheduler v1.34.2 and the API server runs v1.35.0; applying it",
		},
		{
			name:         "a downgrade of one component wins over a wait for another",
			controlPlane: true,
			desired:      []ComponentVersion{kubelet("v1.36.0"), apiServer("v1.34.0")},
			kubelet:      "v1.35.0",
			apiServer:    "v1.35.0",
			wantPhase:    paused,
			wantMessage:  "the configuration names kube-apiserver v1.34.0 and the API server runs v1.35.0; applying it",
		},
		{
			name:         "control-plane images match the API server",
			controlPlane: true,
			desired:      []ComponentVersion{kubelet("v1.35.0"), apiServer("v1.35.0"), scheduler("v1.35.0")},
			kubelet:      "v1.35.0",
			apiServer:    "v1.35.0",
		},
		{
			name:         "API server version unknown",
			controlPlane: true,
			desired:      []ComponentVersion{apiServer("v1.35.0")},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dn, o := worker("n1"), live()
			if tt.controlPlane {
				dn, o = controlPlane("n1"), etcd(live())
			}
			dn.Kubernetes = tt.desired
			o.KubeletVersion, o.APIServerVersion, o.ActiveKubernetes = tt.kubelet, tt.apiServer, tt.active
			in := newInput([]DesiredNode{dn}, map[string]Observation{"n1": o})
			d := startRollout(&in)

			n := node(t, d, "n1")
			switch tt.wantPhase {
			case "":
				assert.Equal(t, d.Actions, acts(act(ActionDryRun, "n1")))
				return
			case paused:
				assert.Equal(t, cond(t, d, v1alpha1.ConditionStalled).Reason, ReasonKubernetesDowngrade)
			}
			assert.Equal(t, len(d.Actions), 0)
			assert.Equal(t, n.Phase, tt.wantPhase)
			assert.Contains(t, n.Message, tt.wantMessage)
		})
	}
}

// startRollout pins the rollout and runs the decision that takes its node
// through preflight.
func startRollout(in *Input) Decision {
	d := Decide(*in)
	in.Status, in.Now = d.Status, in.Now.Add(5*time.Second)
	return Decide(*in)
}

func TestKubernetesDowngradeEmitsOneEvent(t *testing.T) {
	dn := worker("w1")
	dn.Kubernetes = []ComponentVersion{{Component: ComponentKubelet, Version: "v1.34.2"}}
	o := live()
	o.KubeletVersion = "v1.35.0"
	in := newInput([]DesiredNode{dn}, map[string]Observation{"w1": o})

	var downgrades int
	for range 3 {
		d := Decide(in)
		for _, e := range d.Events {
			if e.Reason == ReasonKubernetesDowngrade {
				assert.True(t, e.Warning)
				downgrades++
			}
		}
		in.Status, in.Now = d.Status, in.Now.Add(5*time.Second)
	}
	assert.Equal(t, downgrades, 1)
}

func TestKubernetesHoldLiftsWhenVersionsMatch(t *testing.T) {
	t.Run("the upgrade reaches the node", func(t *testing.T) {
		dn := worker("w1")
		dn.Kubernetes = []ComponentVersion{{Component: ComponentKubelet, Version: "v1.35.0"}}
		o := live()
		o.KubeletVersion = "v1.34.2"
		in := newInput([]DesiredNode{dn}, map[string]Observation{"w1": o})
		d := startRollout(&in)
		require.Equal(t, node(t, d, "w1").Phase, preflight)
		require.Equal(t, len(d.Actions), 0)

		in.Status, in.Now = d.Status, in.Now.Add(time.Minute)
		obs(&in, "w1", func(o *Observation) { o.KubeletVersion = "v1.35.0" })
		d = Decide(in)
		assert.Equal(t, d.Actions, acts(act(ActionDryRun, "w1")))
	})
	t.Run("a paused downgrade continues once the configuration catches up", func(t *testing.T) {
		dn := worker("w1")
		dn.Kubernetes = []ComponentVersion{{Component: ComponentKubelet, Version: "v1.34.2"}}
		o := live()
		o.KubeletVersion = "v1.35.0"
		in := newInput([]DesiredNode{dn}, map[string]Observation{"w1": o})
		d := startRollout(&in)
		require.Equal(t, node(t, d, "w1").Phase, paused)

		in.Status, in.Now = d.Status, in.Now.Add(time.Minute)
		in.Desired.Nodes[0].Kubernetes[0].Version = "v1.35.0"
		d = Decide(in)
		assert.Equal(t, d.Actions, acts(act(ActionDryRun, "w1")))
	})
	t.Run("a node already in sync is not held", func(t *testing.T) {
		dn := worker("w1")
		dn.Kubernetes = []ComponentVersion{{Component: ComponentKubelet, Version: "v1.34.2"}}
		o := healthy()
		o.KubeletVersion = "v1.35.0"
		in := newInput([]DesiredNode{dn}, map[string]Observation{"w1": o})
		d := startRollout(&in)
		assert.NotEqual(t, node(t, d, "w1").Phase, paused)
	})
}

func TestCompareVersions(t *testing.T) {
	tests := []struct {
		a, b string
		want int
		ok   bool
	}{
		{a: "v1.35.0", b: "v1.35.0", want: 0, ok: true},
		{a: "v1.35.1", b: "v1.35.0", want: 1, ok: true},
		{a: "v1.9.0", b: "v1.10.0", want: -1, ok: true},
		{a: "v2.0.0", b: "v1.99.99", want: 1, ok: true},
		{a: "v1.35", b: "v1.35.0"},
		{a: "v1.35.0", b: "latest"},
		{a: "v1.35.0-rc.1", b: "v1.35.0", want: -1, ok: true},
	}
	for _, tt := range tests {
		t.Run(tt.a+" "+tt.b, func(t *testing.T) {
			got, ok := compareVersions(tt.a, tt.b)
			assert.Equal(t, ok, tt.ok)
			assert.Equal(t, got, tt.want)
		})
	}
}
