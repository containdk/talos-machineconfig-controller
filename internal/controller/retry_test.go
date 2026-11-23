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

// A failed try is recorded on the node and issued again, rather than waiting
// out the health timeout. The dry run before it succeeds, so the failure is
// not taken for a rejection.
func TestRealDecideRetriesAFailedTry(t *testing.T) {
	f := newFixture(t)
	f.r.Decide = rollout.Decide
	f.talos.nodes[workerAddr].set([]byte("old"))
	f.talos.failOp(opTry, errors.New("connection reset"))
	f.setMode(v1alpha1.ModeReconcile)

	failedOnce := false
	set := f.runUntil(20, 20*time.Second, func(set *v1alpha1.MachineConfigSet) bool {
		if w := nodeStatus(set, "w1"); w != nil && w.LastAction != nil &&
			w.LastAction.Type == string(rollout.ActionApplyTry) && w.LastAction.Error != "" && !w.LastAction.Acknowledged {
			failedOnce = true
			f.talos.clearOp(opTry)
		}
		return completed(set)
	})
	assert.True(t, failedOnce, "the failed attempt is recorded in status")
	require.NotNil(t, set.Status.Rollout)
	assert.Equal(t, set.Status.Rollout.Phase, v1alpha1.RolloutCompleted)
	w := f.talos.node(workerAddr)
	assert.Equal(t, string(w.active), "resolved:cfg-w1")
	assert.Equal(t, string(w.persisted), "resolved:cfg-w1")

	calls := f.talos.callLog()
	assert.Equal(t, count(calls, "DryRun 10.0.0.2"), 1, "the dry run is not repeated for a failed try")
	assert.Equal(t, count(calls, "ApplyTry 10.0.0.2"), 2)
	assert.Equal(t, count(calls, "Apply 10.0.0.2 NoReboot"), 1)
	c := condition(set, v1alpha1.ConditionStalled)
	require.NotNil(t, c)
	assert.NotEqual(t, c.Reason, rollout.ReasonDryRunRejected)
}
