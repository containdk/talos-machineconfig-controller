package rollout

import (
	"testing"
	"time"

	"github.com/neticdk/go-stdlib/assert"
	"github.com/neticdk/go-stdlib/require"
)

// decideTwice starts the rollout and returns the decision for the first node step.
func decideTwice(t *testing.T, in Input) Decision {
	t.Helper()
	start := Decide(in)
	require.Equal(t, start.Actions, acts(act(ActionPin, "")))
	in.Status = start.Status
	in.Now = in.Now.Add(5 * time.Second)
	return Decide(in)
}

func TestDisruptiveStepsRequireEtcdQuorum(t *testing.T) {
	tests := []struct {
		name        string
		in          func() Input
		wantDrain   bool
		wantMessage string
	}{
		{
			name: "worker reboot waits while etcd has lost quorum",
			in: func() Input {
				in := disruptiveInput()
				in.Cluster.EtcdMembers, in.Cluster.EtcdHealthyMembers = 3, 1
				return in
			},
			wantMessage: "etcd quorum",
		},
		{
			name: "worker reboot waits while etcd membership is unknown",
			in: func() Input {
				in := disruptiveInput()
				in.Cluster.EtcdMembers, in.Cluster.EtcdHealthyMembers = 0, 0
				return in
			},
			wantMessage: "etcd membership",
		},
		{
			name: "worker reboot proceeds with quorum and no margin",
			in: func() Input {
				in := disruptiveInput()
				in.Cluster.EtcdMembers, in.Cluster.EtcdHealthyMembers = 3, 2
				return in
			},
			wantDrain: true,
		},
		{
			name: "healthy member waits when its reboot would cost quorum",
			in: func() Input {
				in := newInput([]DesiredNode{controlPlane("cp1")}, map[string]Observation{"cp1": etcd(needsReboot("machine.kernel.args"))})
				in.ApprovedDigest, in.Cluster.HoldsLease = digestA, true
				in.Cluster.EtcdMembers, in.Cluster.EtcdHealthyMembers = 3, 2
				return in
			},
			wantMessage: "etcd quorum",
		},
		{
			name: "unhealthy member may reboot because the healthy members keep quorum",
			in: func() Input {
				o := etcd(needsReboot("machine.kernel.args"))
				o.EtcdHealthy = false
				in := newInput([]DesiredNode{controlPlane("cp1")}, map[string]Observation{"cp1": o})
				in.ApprovedDigest, in.Cluster.HoldsLease = digestA, true
				in.Cluster.EtcdMembers, in.Cluster.EtcdHealthyMembers = 3, 2
				return in
			},
			wantDrain: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := tt.in()
			d := decideTwice(t, in)
			name := in.Desired.Nodes[0].Name
			if tt.wantDrain {
				assert.Equal(t, d.Actions, acts(act(ActionCordon, name), act(ActionDrainStep, name)))
				return
			}
			assert.Equal(t, len(d.Actions), 0)
			assert.Contains(t, node(t, d, name).Message, tt.wantMessage)
		})
	}
}
