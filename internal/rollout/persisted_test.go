package rollout

import (
	"testing"
	"time"

	"github.com/neticdk/go-stdlib/assert"
	"github.com/neticdk/go-stdlib/require"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
)

// missing is o on a node without a persisted MachineConfig resource.
func missing(o Observation) Observation {
	o.PersistedInSync = false
	o.PersistedMissing = true
	return o
}

func TestMissingPersistedConfigOnAnIdleNode(t *testing.T) {
	tests := []struct {
		name    string
		obs     Observation
		phase   v1alpha1.NodePhase
		actions []Action
	}{
		{
			// Booted from STATE, nothing applied since: the persisted
			// configuration is the one it runs.
			name:  "active matches",
			obs:   missing(healthy()),
			phase: v1alpha1.NodeInSync,
		},
		{
			name:    "active differs",
			obs:     missing(live()),
			phase:   v1alpha1.NodePending,
			actions: acts(act(ActionPin, "")),
		},
		{
			// With the resource present, the same active match and a stale
			// persisted slot is a try someone else issued, which a rollout
			// verifies and commits.
			name:    "present and stale",
			obs:     tried(),
			phase:   v1alpha1.NodePending,
			actions: acts(act(ActionPin, "")),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := newInput([]DesiredNode{worker("w1")}, map[string]Observation{"w1": tt.obs})
			d := Decide(in)
			assert.Equal(t, node(t, d, "w1").Phase, tt.phase)
			assert.Equal(t, d.Actions, tt.actions)
		})
	}
}

func TestMissingPersistedConfigDuringOwnTryIsNotCommitted(t *testing.T) {
	in := triedInput(t)
	in.Nodes["w1"] = missing(tried())
	in.Now = in.Now.Add(time.Minute)
	d := Decide(in)
	assert.Equal(t, node(t, d, "w1").Phase, v1alpha1.NodeCommitting)
	assertCommit(t, d, "w1")
}

func TestResolveMissingPersistedLeavesTheInputAlone(t *testing.T) {
	nodes := map[string]Observation{"w1": missing(healthy())}
	out := resolveMissingPersisted(nodes, nil)
	require.True(t, out["w1"].PersistedInSync)
	assert.False(t, nodes["w1"].PersistedInSync)
}
