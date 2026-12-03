package rollout

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
)

// Scenario 6 of the plan: a VM live migration is progress, not a block, but
// one that outlasts the drain timeout fails the node like a blocked drain does,
// with the migrating pod named and the node left cordoned for an operator.
func TestLiveMigrationPastTheDrainTimeoutFails(t *testing.T) {
	const launcher = "vms/virt-launcher-vm-1"
	migrating := func(in *Input) {
		obs(in, "w1", func(o *Observation) {
			o.Unschedulable = true
			o.DrainMigrating = []string{launcher}
		})
	}
	ds := run(t, disruptiveInput(), append(startDisruptive()[:3],
		step{
			name: "migrating", after: 5 * time.Second, change: migrating,
			want: want{nodes: map[string]v1alpha1.NodePhase{"w1": draining},
				actions: acts(act(ActionDrainStep, "w1")), requeue: requeueFast},
		},
		step{
			name: "still migrating within the timeout", after: 20 * time.Minute,
			want: want{nodes: map[string]v1alpha1.NodePhase{"w1": draining},
				actions: acts(act(ActionDrainStep, "w1")), requeue: requeueFast},
		},
		step{
			name: "timeout", after: 10 * time.Minute,
			want: want{rollout: rolloutPaused, nodes: map[string]v1alpha1.NodePhase{"w1": failed},
				events: evs(ReasonNodeFailed),
				conds:  map[string]metav1.ConditionStatus{v1alpha1.ConditionStalled: condTrue}},
		},
	))

	require.Len(t, ds, 6)
	assert.Contains(t, node(t, ds[3], "w1").Message, "migrating "+launcher)
	n := node(t, ds[5], "w1")
	assert.Contains(t, n.Message, "migrating "+launcher)
	assert.Contains(t, n.Message, "stays cordoned")
	assert.True(t, n.CordonedByController)
	assert.Zero(t, count(ds, ActionApplyStaged, "w1"))
	assert.Zero(t, count(ds, ActionReboot, "w1"))
}
