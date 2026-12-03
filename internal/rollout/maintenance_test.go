package rollout

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
)

var maintenancePhase = v1alpha1.NodeMaintenance

// inMaintenance is a node that runs Talos in maintenance mode.
func inMaintenance() Observation {
	return Observation{Maintenance: true}
}

// noActionsFor fails when d sends anything to node.
func noActionsFor(t *testing.T, d Decision, node string) {
	t.Helper()
	for _, a := range d.Actions {
		assert.NotEqual(t, node, a.Node, "action %s sent to a node in maintenance mode", a.Type)
	}
}

func TestMaintenanceNodeIsLeftOutOfANewRollout(t *testing.T) {
	in := newInput([]DesiredNode{worker("w1"), worker("w2")}, map[string]Observation{"w1": inMaintenance(), "w2": live()})

	d := Decide(in)

	assert.Equal(t, maintenancePhase, node(t, d, "w1").Phase)
	assert.Equal(t, msgMaintenance, node(t, d, "w1").Message)
	assert.Equal(t, pending, node(t, d, "w2").Phase)
	assert.Equal(t, []string{ReasonRolloutStarted}, reasons(d), "a node never seen running is not a warning")

	in.Status, in.Now = d.Status, in.Now.Add(5*time.Second)
	d = Decide(in)

	assert.Equal(t, []Action{act(ActionDryRun, "w2")}, d.Actions)
	noActionsFor(t, d, "w1")
}

func TestNodeThatFallsIntoMaintenanceIsReported(t *testing.T) {
	in := newInput([]DesiredNode{worker("w1"), worker("w2")}, map[string]Observation{"w1": inMaintenance(), "w2": healthy()})
	in.Status = v1alpha1.MachineConfigSetStatus{Nodes: []v1alpha1.NodeStatus{
		{Name: "w1", Phase: inSync},
		{Name: "w2", Phase: inSync},
	}}

	d := Decide(in)

	assert.Nil(t, d.Status.Rollout)
	assert.Empty(t, d.Actions)
	assert.Equal(t, maintenancePhase, node(t, d, "w1").Phase)
	require.Len(t, d.Events, 1)
	assert.True(t, d.Events[0].Warning)
	assert.Equal(t, ReasonNodeMaintenance, d.Events[0].Reason)
	assert.Contains(t, cond(t, d, v1alpha1.ConditionReady).Message, "in maintenance mode: w1")
}

func TestMaintenanceInAnActiveRollout(t *testing.T) {
	tests := []struct {
		name      string
		status    v1alpha1.NodeStatus
		wantPhase v1alpha1.NodePhase
	}{
		{name: "pending leaves the rollout", status: v1alpha1.NodeStatus{Name: "w1", Phase: pending}, wantPhase: maintenancePhase},
		{name: "awaiting approval leaves the rollout", status: v1alpha1.NodeStatus{Name: "w1", Phase: awaitingAppr}, wantPhase: maintenancePhase},
		{name: "held leaves the rollout", status: v1alpha1.NodeStatus{Name: "w1", Phase: held}, wantPhase: maintenancePhase},
		{name: "mid-try fails", status: v1alpha1.NodeStatus{Name: "w1", Phase: verifying, Try: &v1alpha1.TryStatus{BootID: "boot-1"}}, wantPhase: failed},
		{name: "rebooting fails", status: v1alpha1.NodeStatus{Name: "w1", Phase: rebooting, BootID: "boot-1"}, wantPhase: failed},
		{name: "draining fails", status: v1alpha1.NodeStatus{Name: "w1", Phase: draining, CordonedByController: true}, wantPhase: failed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := newInput([]DesiredNode{worker("w1"), worker("w2")}, map[string]Observation{"w1": inMaintenance(), "w2": live()})
			in.Status = activeRollout(tt.status, v1alpha1.NodeStatus{Name: "w2", Phase: pending})

			d := Decide(in)

			assert.Equal(t, tt.wantPhase, node(t, d, "w1").Phase)
			noActionsFor(t, d, "w1")
			if tt.wantPhase == failed {
				assert.Equal(t, rolloutPaused, d.Status.Rollout.Phase)
				assert.Equal(t, condTrue, cond(t, d, v1alpha1.ConditionStalled).Status)
				assert.Contains(t, node(t, d, "w1").Message, "Talos maintenance mode")
				assert.Empty(t, d.Actions, "nothing else moves while the node is failed")
				return
			}
			assert.Equal(t, []Action{act(ActionDryRun, "w2")}, d.Actions)
		})
	}
}

func TestInstalledNodeLeavesMaintenance(t *testing.T) {
	in := newInput([]DesiredNode{worker("w1"), worker("w2")}, map[string]Observation{"w1": live(), "w2": live()})
	in.Status = activeRollout(
		v1alpha1.NodeStatus{Name: "w1", Phase: maintenancePhase},
		v1alpha1.NodeStatus{Name: "w2", Phase: preflight},
	)

	d := Decide(in)

	assert.Equal(t, pending, node(t, d, "w1").Phase, "a node that now has a configuration joins the rollout")
}

func TestRolloutCompletesAroundAMaintenanceNode(t *testing.T) {
	in := newInput([]DesiredNode{worker("w1"), worker("w2")}, map[string]Observation{"w1": inMaintenance(), "w2": healthy()})
	in.Status = activeRollout(
		v1alpha1.NodeStatus{Name: "w1", Phase: maintenancePhase},
		v1alpha1.NodeStatus{Name: "w2", Phase: completed},
	)

	d := Decide(in)

	assert.Equal(t, rolloutDone, d.Status.Rollout.Phase)
	assert.Contains(t, d.Status.Rollout.Message, "in maintenance mode: w1")
}
