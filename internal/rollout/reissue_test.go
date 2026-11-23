package rollout

import (
	"testing"
	"time"

	"github.com/neticdk/go-stdlib/assert"
	"github.com/neticdk/go-stdlib/require"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
)

// rebootingInput drives a disruptive rollout to Rebooting with boot-1 recorded.
func rebootingInput(t *testing.T) Input {
	t.Helper()
	in := disruptiveInput()
	d := startNode(t, &in)
	in.Status, in.Now = d.Status, in.Now.Add(5*time.Second)
	obs(&in, "w1", func(o *Observation) { o.Unschedulable, o.DrainDone = true, true })
	d = Decide(in)
	require.Equal(t, d.Actions, acts(act(ActionApplyStaged, "w1")))
	in.Status, in.Now = d.Status, in.Now.Add(5*time.Second)
	in.Nodes["w1"] = staged(in.Nodes["w1"])
	d = Decide(in)
	require.Equal(t, d.Actions, acts(act(ActionReboot, "w1")))
	require.Equal(t, node(t, d, "w1").RebootCount, int32(1))
	in.Status = d.Status
	// The controller keeps drain results only while a node is Draining.
	obs(&in, "w1", func(o *Observation) { o.DrainDone = false })
	return in
}

// reissueToDraining moves a node whose reboot never landed back to Draining.
func reissueToDraining(t *testing.T, in *Input) {
	t.Helper()
	in.Now = in.Now.Add(3 * time.Minute)
	d := Decide(*in)
	require.Equal(t, node(t, d, "w1").Phase, v1alpha1.NodeDraining)
	in.Status = d.Status
}

func TestRebootReissueConditions(t *testing.T) {
	tests := []struct {
		name    string
		after   time.Duration
		change  func(in *Input)
		reissue bool
	}{
		{name: "unacknowledged, same boot, healthy, after the delay", after: 3 * time.Minute, reissue: true},
		{name: "too early", after: 30 * time.Second},
		{name: "acknowledged", after: 3 * time.Minute, change: acknowledge("w1")},
		{
			name: "shutting down", after: 3 * time.Minute,
			change: func(in *Input) { obs(in, "w1", func(o *Observation) { o.TalosHealthy = false }) },
		},
		{
			name: "unreachable", after: 3 * time.Minute,
			change: func(in *Input) { obs(in, "w1", func(o *Observation) { o.TalosReachable = false }) },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := rebootingInput(t)
			in.Now = in.Now.Add(tt.after)
			if tt.change != nil {
				tt.change(&in)
			}
			d := Decide(in)
			assert.Equal(t, count([]Decision{d}, ActionReboot, "w1"), 0, "a re-issue never reboots directly")
			if tt.reissue {
				assert.Equal(t, node(t, d, "w1").Phase, v1alpha1.NodeDraining)
				assert.Equal(t, d.Actions, acts(act(ActionDrainStep, "w1")))
				assert.Equal(t, node(t, d, "w1").RebootCount, int32(1), "the first reboot still counts")
				return
			}
			assert.Equal(t, node(t, d, "w1").Phase, v1alpha1.NodeRebooting)
		})
	}
}

func TestRebootReissueRunsEveryGateAgain(t *testing.T) {
	tests := []struct {
		name   string
		change func(in *Input)
		want   v1alpha1.NodePhase
	}{
		{
			name:   "drain not complete",
			change: func(*Input) {},
			want:   v1alpha1.NodeDraining,
		},
		{
			name: "volumes still attached",
			change: func(in *Input) {
				obs(in, "w1", func(o *Observation) { o.DrainAttachedVolumes = []string{"pv-data"} })
			},
			want: v1alpha1.NodeDraining,
		},
		{
			name: "etcd lost quorum",
			change: func(in *Input) {
				obs(in, "w1", func(o *Observation) { o.DrainDone = true })
				in.Cluster.EtcdHealthyMembers = 1
			},
			want: v1alpha1.NodeDraining,
		},
		{
			name: "lease no longer held",
			change: func(in *Input) {
				obs(in, "w1", func(o *Observation) { o.DrainDone = true })
				in.Cluster.HoldsLease = false
			},
			want: v1alpha1.NodeDraining,
		},
		{
			name: "budget exhausted by another node",
			change: func(in *Input) {
				obs(in, "w1", func(o *Observation) { o.DrainDone = true })
				in.Cluster.Unavailable = []string{"w9"}
			},
			want: v1alpha1.NodeDraining,
		},
		{
			name: "approval withdrawn",
			change: func(in *Input) {
				obs(in, "w1", func(o *Observation) { o.DrainDone = true })
				in.ApprovedDigest = ""
			},
			want: v1alpha1.NodeAwaitingApproval,
		},
		{
			name: "controller moved onto the node",
			change: func(in *Input) {
				obs(in, "w1", func(o *Observation) { o.DrainDone = true })
				in.Cluster.ControllerNode = "w1"
			},
			want: v1alpha1.NodePaused,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := rebootingInput(t)
			reissueToDraining(t, &in)
			in.Now = in.Now.Add(5 * time.Second)
			tt.change(&in)
			d := Decide(in)
			assert.Equal(t, count([]Decision{d}, ActionReboot, "w1"), 0)
			assert.Equal(t, count([]Decision{d}, ActionApplyStaged, "w1"), 0)
			assert.Equal(t, node(t, d, "w1").Phase, tt.want)
		})
	}

	t.Run("all gates pass: staged, then the second and last reboot", func(t *testing.T) {
		in := rebootingInput(t)
		reissueToDraining(t, &in)
		in.Now = in.Now.Add(5 * time.Second)
		obs(&in, "w1", func(o *Observation) { o.DrainDone = true })
		d := Decide(in)
		assert.Equal(t, d.Actions, acts(act(ActionApplyStaged, "w1")))
		assert.Equal(t, node(t, d, "w1").Phase, v1alpha1.NodeStaging)

		in.Status = d.Status
		in.Now = in.Now.Add(5 * time.Second)
		d = Decide(in)
		assert.Equal(t, d.Actions, acts(act(ActionReboot, "w1")))
		assert.Equal(t, node(t, d, "w1").RebootCount, int32(2))
	})
}

func TestRebootIsNeverIssuedMoreThanTwice(t *testing.T) {
	in := rebootingInput(t)
	reboots := 1
	for range 8 {
		in.Now = in.Now.Add(3 * time.Minute)
		// Every drain completes at once and the stage persists at once, so
		// only the reboot cap stops a reboot.
		obs(&in, "w1", func(o *Observation) { o.DrainDone = true })
		d := Decide(in)
		reboots += count([]Decision{d}, ActionReboot, "w1")
		in.Status = d.Status
	}
	assert.Equal(t, reboots, maxRebootAttempts)
}
