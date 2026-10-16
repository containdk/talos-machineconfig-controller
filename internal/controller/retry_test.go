package controller

import (
	"errors"
	"testing"
	"time"

	"github.com/neticdk/go-stdlib/assert"
	"github.com/neticdk/go-stdlib/require"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
	"github.com/containdk/talos-machineconfig-controller/internal/rollout"
)

// A failed live apply is recorded on the node and issued again, rather than
// waiting out the health timeout.
func TestRealDecideRetriesAFailedLiveApply(t *testing.T) {
	f := newFixture(t)
	f.r.Decide = rollout.Decide
	f.talos.nodes[workerAddr].config = []byte("old")
	f.talos.mu.Lock()
	f.talos.applyErr = errors.New("connection reset")
	f.talos.mu.Unlock()

	var failedOnce bool
	var set *v1alpha1.MachineConfigSet
	for range 20 {
		f.mustReconcile()
		set = f.get(setName)
		for _, n := range set.Status.Nodes {
			if la := n.LastAction; la != nil && la.Error != "" && !la.Acknowledged {
				failedOnce = true
				f.talos.mu.Lock()
				f.talos.applyErr = nil
				f.talos.mu.Unlock()
			}
		}
		f.advance(20 * time.Second)
		if set.Status.Rollout != nil && set.Status.Rollout.Phase == v1alpha1.RolloutCompleted {
			break
		}
	}
	assert.True(t, failedOnce, "the failed attempt is recorded in status")
	require.NotNil(t, set.Status.Rollout)
	assert.Equal(t, set.Status.Rollout.Phase, v1alpha1.RolloutCompleted)
	assert.Equal(t, string(f.talos.nodes[workerAddr].config), "resolved:cfg-w1")
}
