package controller

import (
	"strings"
	"testing"
	"time"

	"github.com/neticdk/go-stdlib/assert"
	"github.com/neticdk/go-stdlib/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
	"github.com/containdk/talos-machineconfig-controller/internal/rollout"
)

// These tests run the real rollout.Decide against the fakes.

func TestRealDecideNonDisruptiveRollout(t *testing.T) {
	f := newFixture(t)
	f.r.Decide = rollout.Decide
	f.talos.nodes[workerAddr].config = []byte("old")

	var set *v1alpha1.MachineConfigSet
	for range 20 {
		f.mustReconcile()
		f.advance(time.Minute)
		set = f.get(setName)
		if set.Status.LastAppliedRevision == "rev1" && set.Status.Rollout != nil && set.Status.Rollout.Phase == v1alpha1.RolloutCompleted {
			break
		}
	}
	require.NotNil(t, set.Status.Rollout)
	assert.Equal(t, set.Status.Rollout.Phase, v1alpha1.RolloutCompleted)
	assert.Equal(t, set.Status.LastAppliedDigest, f.desiredDigest())
	assert.Equal(t, string(f.talos.nodes[workerAddr].config), "resolved:cfg-w1")

	applies := 0
	for _, c := range f.talos.callLog() {
		assert.False(t, strings.HasPrefix(c, "Reboot"), "no reboot on a live change")
		if c == "Apply 10.0.0.2 NoReboot" {
			applies++
		}
	}
	assert.Equal(t, applies, 1)
	assert.Equal(t, f.snaps.saves, 1)
	assert.Len(t, f.snaps.deletes, 1)
}

func TestRealDecideRebootWaitsForApproval(t *testing.T) {
	f := newFixture(t)
	f.r.Decide = rollout.Decide
	f.nodes[1].Tokenized = []byte("cfg-w1-reboot")
	f.fetcher.set("rev1", f.nodes)

	for range 5 {
		f.mustReconcile()
		f.advance(time.Minute)
	}
	set := f.get(setName)
	c := condition(set, v1alpha1.ConditionApprovalRequired)
	require.NotNil(t, c)
	assert.Equal(t, c.Status, metav1.ConditionTrue)
	assert.Contains(t, c.Message, f.desiredDigest())
	assert.Empty(t, f.talos.callLog(), "nothing is applied or rebooted without approval")
	assert.Empty(t, f.kube.callLog(), "nothing is cordoned or drained without approval")
}
