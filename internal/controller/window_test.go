package controller

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
	"github.com/containdk/talos-machineconfig-controller/internal/kubernetes"
	"github.com/containdk/talos-machineconfig-controller/internal/rollout"
)

// A node still draining when the upgrade window's cutoff passes is
// uncordoned and left unchanged, and drained again in the next window.
func TestWindowCutoffUncordonsADrainingNode(t *testing.T) {
	f := newFixture(t)
	start := f.clock()
	f.updateSet(func(s *v1alpha1.MachineConfigSet) {
		s.Spec.Rollout.Window = &v1alpha1.UpgradeWindow{
			TimeZone: "Europe/Copenhagen",
			Ranges: []v1alpha1.WindowRange{
				{Start: metav1.NewTime(start.Add(-time.Hour)), End: metav1.NewTime(start.Add(2 * time.Hour))},
				{Start: metav1.NewTime(start.Add(5 * time.Hour)), End: metav1.NewTime(start.Add(8 * time.Hour))},
			},
		}
	})
	f.needsRebootOn(1)
	f.kube.mu.Lock()
	f.kube.drain = kubernetes.DrainResult{Remaining: 1, BlockedBy: []string{"default/app"}}
	f.kube.mu.Unlock()
	f.realDecide()

	set := f.runUntil(10, 5*time.Second, nodePhase(v1alpha1.NodeDraining, "w1"))
	require.Equal(t, v1alpha1.NodeDraining, nodeStatus(set, "w1").Phase)
	require.True(t, f.kube.isCordoned("w1"))
	require.NotNil(t, set.Status.Window)
	assert.True(t, set.Status.Window.Open)

	// Less than the 50 minutes a reboot needs after the drain remain.
	f.advance(time.Hour + 15*time.Minute)
	f.mustReconcile()
	set = f.get(setName)
	assert.False(t, f.kube.isCordoned("w1"), "uncordoned at the cutoff")
	assert.Equal(t, v1alpha1.NodePreflight, nodeStatus(set, "w1").Phase)
	assert.True(t, hasEvent(f.events(), "Normal "+rollout.ReasonWindowClosed))

	// The drain is now free to finish, but the window has closed.
	f.kube.mu.Lock()
	f.kube.drain = kubernetes.DrainResult{Done: true}
	f.kube.mu.Unlock()
	for range 5 {
		f.advance(10 * time.Minute)
		f.mustReconcile()
	}
	set = f.get(setName)
	w := nodeStatus(set, "w1")
	assert.Equal(t, v1alpha1.NodePreflight, w.Phase)
	assert.False(t, w.CordonedByController)
	assert.Contains(t, w.Message, "waiting for the upgrade window")
	assert.False(t, f.kube.isCordoned("w1"))
	assert.Empty(t, writes(f.talos.callLog()), "nothing is staged or rebooted")
	require.NotNil(t, set.Status.Window)
	assert.False(t, set.Status.Window.Open)
	require.NotNil(t, set.Status.Window.NextOpening)
	assert.True(t, start.Add(5*time.Hour).Equal(set.Status.Window.NextOpening.Time))

	f.advance(start.Add(5 * time.Hour).Sub(f.clock()))
	set = f.runUntil(60, 20*time.Second, completed)
	assert.Equal(t, v1alpha1.RolloutCompleted, rolloutPhase(t, set))
	calls := f.talos.callLog()
	assert.Equal(t, 1, count(calls, "Apply 10.0.0.2 Staged"))
	assert.Equal(t, 1, count(calls, "Reboot 10.0.0.2"))
	kcalls := f.kube.callLog()
	assert.Equal(t, 2, count(kcalls, "Cordon w1"))
	assert.Equal(t, 2, count(kcalls, "Uncordon w1"))
	assert.False(t, f.kube.isCordoned("w1"))
}

func TestWindowValidation(t *testing.T) {
	ns := newNamespace(t)
	at := metav1.NewTime(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC))
	weekly := func(start, d string, days ...v1alpha1.Weekday) v1alpha1.RecurringWindow {
		dur, err := time.ParseDuration(d)
		require.NoError(t, err)
		return v1alpha1.RecurringWindow{Days: days, Start: start, Duration: metav1.Duration{Duration: dur}}
	}
	tests := []struct {
		name  string
		w     v1alpha1.UpgradeWindow
		valid bool
	}{
		{name: "recurring", w: v1alpha1.UpgradeWindow{TimeZone: "Europe/Copenhagen", Recurring: []v1alpha1.RecurringWindow{weekly("22:00", "4h", "Tuesday", "Thursday")}}, valid: true},
		{name: "range", w: v1alpha1.UpgradeWindow{Ranges: []v1alpha1.WindowRange{{Start: at, End: metav1.NewTime(at.Add(time.Hour))}}}, valid: true},
		{name: "empty", w: v1alpha1.UpgradeWindow{}},
		{name: "range backwards", w: v1alpha1.UpgradeWindow{Ranges: []v1alpha1.WindowRange{{Start: at, End: metav1.NewTime(at.Add(-time.Hour))}}}},
		{name: "zero duration", w: v1alpha1.UpgradeWindow{Recurring: []v1alpha1.RecurringWindow{weekly("22:00", "0s", "Monday")}}},
		{name: "longer than a week", w: v1alpha1.UpgradeWindow{Recurring: []v1alpha1.RecurringWindow{weekly("22:00", "169h", "Monday")}}},
		{name: "bad start", w: v1alpha1.UpgradeWindow{Recurring: []v1alpha1.RecurringWindow{weekly("7:00", "1h", "Monday")}}},
		{name: "unknown day", w: v1alpha1.UpgradeWindow{Recurring: []v1alpha1.RecurringWindow{weekly("07:00", "1h", "Funday")}}},
		{name: "no days", w: v1alpha1.UpgradeWindow{Recurring: []v1alpha1.RecurringWindow{weekly("07:00", "1h")}}},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			set := &v1alpha1.MachineConfigSet{
				ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("window-%d", i), Namespace: ns},
				Spec: v1alpha1.MachineConfigSetSpec{
					ClusterRef: v1alpha1.LocalObjectReference{Name: clusterName},
					SourceRef:  v1alpha1.SourceReference{Kind: "GitRepository", Name: "repo"},
					Path:       "clusters/c1/talos",
					Rollout:    v1alpha1.RolloutPolicy{Window: &tt.w},
				},
			}
			err := k8sClient.Create(context.Background(), set)
			if tt.valid {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.True(t, apierrors.IsInvalid(err), err.Error())
		})
	}
}
