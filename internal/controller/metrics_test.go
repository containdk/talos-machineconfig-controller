package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
	"github.com/containdk/talos-machineconfig-controller/internal/kubernetes"
	"github.com/containdk/talos-machineconfig-controller/internal/rollout"
	"github.com/containdk/talos-machineconfig-controller/internal/source"
	"github.com/containdk/talos-machineconfig-controller/internal/talos"
)

func metricsSet(st v1alpha1.MachineConfigSetStatus) *v1alpha1.MachineConfigSet {
	return &v1alpha1.MachineConfigSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: "talos-system", Name: "workload"},
		Spec: v1alpha1.MachineConfigSetSpec{
			ClusterRef: v1alpha1.LocalObjectReference{Name: "workload"},
			Mode:       v1alpha1.ModeReconcile,
		},
		Status: st,
	}
}

func gaugeValue(t *testing.T, v *prometheus.GaugeVec, extra ...string) float64 {
	t.Helper()
	labels := prometheus.Labels{labelSetNamespace: "talos-system", labelSet: "workload", labelCluster: "workload"}
	for i := 0; i+1 < len(extra); i += 2 {
		labels[extra[i]] = extra[i+1]
	}
	g, err := v.GetMetricWith(labels)
	require.NoError(t, err)
	return testutil.ToFloat64(g)
}

func stalledCond(reason string) metav1.Condition {
	return metav1.Condition{Type: v1alpha1.ConditionStalled, Status: metav1.ConditionTrue, Reason: reason}
}

func TestMetricsFollowStatusTransitions(t *testing.T) {
	m := NewMetrics(prometheus.NewRegistry())

	// A rollout drains w1 and waits for an approval on nothing else.
	draining := v1alpha1.MachineConfigSetStatus{
		LastAppliedRevision: "rev1",
		Rollout:             &v1alpha1.RolloutStatus{Revision: "rev2", Phase: v1alpha1.RolloutProgressing},
		Nodes: []v1alpha1.NodeStatus{
			{Name: "cp1", Phase: v1alpha1.NodeCompleted},
			{Name: "w1", Phase: v1alpha1.NodeDraining},
			{Name: "w2", Phase: v1alpha1.NodePending},
		},
		Conditions: []metav1.Condition{
			{Type: v1alpha1.ConditionSourceReady, Status: metav1.ConditionTrue, Reason: ReasonArtifactReady},
		},
	}
	m.observeSet(metricsSet(draining), "rev2")
	assert.Equal(t, 1.0, gaugeValue(t, m.rolloutPhase, labelPhase, "Progressing"))
	assert.Equal(t, 0.0, gaugeValue(t, m.rolloutPhase, labelPhase, "Paused"))
	assert.Equal(t, 1.0, gaugeValue(t, m.nodes, labelPhase, "Draining"))
	assert.Equal(t, 0.0, gaugeValue(t, m.nodes, labelPhase, "Failed"))
	assert.Equal(t, 2.0, gaugeValue(t, m.nodesOutOfSync))
	assert.Equal(t, 1.0, gaugeValue(t, m.sourceReady))
	assert.Equal(t, 0.0, gaugeValue(t, m.approvalRequired))
	assert.Equal(t, 1.0, gaugeValue(t, m.nodeDisrupted, labelNode, "w1"))
	assert.Equal(t, 1, testutil.CollectAndCount(m.nodeDisrupted))
	assert.Equal(t, 0, testutil.CollectAndCount(m.stalled))
	assert.Equal(t, 1.0, gaugeValue(t, m.info, labelMode, "Reconcile", labelRevision, "rev2", labelApplied, "rev1"))

	// w1 fails: the rollout pauses, and w1 no longer counts as disrupted on purpose.
	failed := *draining.DeepCopy()
	failed.Rollout.Phase = v1alpha1.RolloutPaused
	failed.Nodes[1].Phase = v1alpha1.NodeFailed
	failed.Conditions = append(failed.Conditions, stalledCond(rollout.ReasonNodeFailed))
	m.observeSet(metricsSet(failed), "rev2")
	assert.Equal(t, 1.0, gaugeValue(t, m.rolloutPhase, labelPhase, "Paused"))
	assert.Equal(t, 0.0, gaugeValue(t, m.rolloutPhase, labelPhase, "Progressing"))
	assert.Equal(t, 1.0, gaugeValue(t, m.nodes, labelPhase, "Failed"))
	assert.Equal(t, 0.0, gaugeValue(t, m.nodes, labelPhase, "Draining"))
	assert.Equal(t, 0, testutil.CollectAndCount(m.nodeDisrupted))
	assert.Equal(t, 1.0, gaugeValue(t, m.stalled, labelReason, rollout.ReasonNodeFailed))

	// A reason outside the documented set is reported as Other, and replaces the old series.
	odd := *failed.DeepCopy()
	odd.Conditions[1] = stalledCond("SomethingNew")
	m.observeSet(metricsSet(odd), "rev2")
	assert.Equal(t, 1, testutil.CollectAndCount(m.stalled))
	assert.Equal(t, 1.0, gaugeValue(t, m.stalled, labelReason, reasonOther))

	// Approval required.
	approval := *draining.DeepCopy()
	approval.Rollout.Phase = v1alpha1.RolloutAwaitingApproval
	approval.Nodes[1].Phase = v1alpha1.NodeAwaitingApproval
	approval.Conditions = append(approval.Conditions,
		metav1.Condition{Type: v1alpha1.ConditionApprovalRequired, Status: metav1.ConditionTrue, Reason: "AwaitingApproval"})
	m.observeSet(metricsSet(approval), "rev2")
	assert.Equal(t, 1.0, gaugeValue(t, m.approvalRequired))
	assert.Equal(t, 1.0, gaugeValue(t, m.rolloutPhase, labelPhase, "AwaitingApproval"))
	assert.Equal(t, 0, testutil.CollectAndCount(m.stalled))

	// Completed: the revision label moves, and only one info series is left.
	done := v1alpha1.MachineConfigSetStatus{
		LastAppliedRevision: "rev2",
		Rollout:             &v1alpha1.RolloutStatus{Revision: "rev2", Phase: v1alpha1.RolloutCompleted},
		Nodes: []v1alpha1.NodeStatus{
			{Name: "cp1", Phase: v1alpha1.NodeInSync},
			{Name: "w1", Phase: v1alpha1.NodeInSync},
			{Name: "w2", Phase: v1alpha1.NodeInSync},
		},
	}
	m.observeSet(metricsSet(done), "rev2")
	assert.Equal(t, 1.0, gaugeValue(t, m.rolloutPhase, labelPhase, "Completed"))
	assert.Equal(t, 0.0, gaugeValue(t, m.nodesOutOfSync))
	assert.Equal(t, 3.0, gaugeValue(t, m.nodes, labelPhase, "InSync"))
	assert.Equal(t, 0.0, gaugeValue(t, m.sourceReady))
	assert.Equal(t, 1, testutil.CollectAndCount(m.info))
	assert.Equal(t, 1.0, gaugeValue(t, m.info, labelMode, "Reconcile", labelRevision, "rev2", labelApplied, "rev2"))

	m.forget(types.NamespacedName{Namespace: "talos-system", Name: "workload"})
	assert.Equal(t, 0, testutil.CollectAndCount(m.nodes))
	assert.Equal(t, 0, testutil.CollectAndCount(m.info))
	assert.Equal(t, 0, testutil.CollectAndCount(m.rolloutPhase))
}

func TestMetricsNoRolloutAndDiffOnlyDrift(t *testing.T) {
	m := NewMetrics(prometheus.NewRegistry())
	set := metricsSet(v1alpha1.MachineConfigSetStatus{
		Nodes: []v1alpha1.NodeStatus{{Name: "w1", Phase: v1alpha1.NodeOutOfSync}, {Name: "w2"}},
	})
	set.Spec.Mode = ""
	m.observeSet(set, "rev1")
	assert.Equal(t, 1.0, gaugeValue(t, m.rolloutPhase, labelPhase, rolloutPhaseNone))
	assert.Equal(t, 1.0, gaugeValue(t, m.nodes, labelPhase, "OutOfSync"))
	assert.Equal(t, 1.0, gaugeValue(t, m.nodes, labelPhase, nodePhaseUnknown))
	assert.Equal(t, 1.0, gaugeValue(t, m.info, labelMode, "DiffOnly", labelRevision, "rev1", labelApplied, ""))
}

func TestDisrupting(t *testing.T) {
	for _, tc := range []struct {
		node v1alpha1.NodeStatus
		want bool
	}{
		{v1alpha1.NodeStatus{Phase: v1alpha1.NodeDraining}, true},
		{v1alpha1.NodeStatus{Phase: v1alpha1.NodeStaging}, true},
		{v1alpha1.NodeStatus{Phase: v1alpha1.NodeUpgrading}, true},
		{v1alpha1.NodeStatus{Phase: v1alpha1.NodeRebooting}, true},
		{v1alpha1.NodeStatus{Phase: v1alpha1.NodeRecovering}, true},
		{v1alpha1.NodeStatus{Phase: v1alpha1.NodeVerifying, RebootCount: 1}, true},
		{v1alpha1.NodeStatus{Phase: v1alpha1.NodeVerifying}, false},
		{v1alpha1.NodeStatus{Phase: v1alpha1.NodeApplying}, false},
		{v1alpha1.NodeStatus{Phase: v1alpha1.NodeFailed, CordonedByController: true}, false},
		{v1alpha1.NodeStatus{Phase: v1alpha1.NodePaused, CordonedByController: true}, false},
		// An install in the operation runner outlives a change of phase,
		// such as a node failed by another check while the call runs.
		{v1alpha1.NodeStatus{Phase: v1alpha1.NodeFailed, Operation: &v1alpha1.OperationStatus{Type: string(rollout.ActionUpgrade)}}, true},
		{v1alpha1.NodeStatus{Phase: v1alpha1.NodePreflight, Operation: &v1alpha1.OperationStatus{Type: string(rollout.ActionPullInstaller)}}, false},
	} {
		t.Run(fmt.Sprintf("%s/%d/%v", tc.node.Phase, tc.node.RebootCount, tc.node.Operation != nil), func(t *testing.T) {
			assert.Equal(t, tc.want, disrupting(tc.node))
		})
	}
}

func TestStallReasonsCoverDecidePauses(t *testing.T) {
	// Every pause reason Decide or the reconciler sets is in the documented set.
	for _, r := range []string{
		rollout.ReasonDiffOnly, rollout.ReasonNodeFailed, rollout.ReasonRebootDisabled,
		rollout.ReasonControllerNode, rollout.ReasonSingleControlPlane, rollout.ReasonEtcdQuorum,
		rollout.ReasonDigestMismatch, rollout.ReasonDryRunRejected, rollout.ReasonConfigRejected,
		rollout.ReasonKubernetesDowngrade, rollout.ReasonTalosDowngrade, rollout.ReasonInstallerPull,
		rollout.ReasonInstallerNotPinned, rollout.ReasonUnsupportedVersionStep,
		rollout.ReasonUnsupportedKubernetes, rollout.ReasonKubernetesVersionSkip,
		rollout.ReasonKubernetesWithTalos, rollout.ReasonIntermediateConfig,
		rollout.ReasonApprovalRecord, rollout.ReasonWindowInvalid, rollout.ReasonWindowTooShort,
		rollout.ReasonHandoverUnverified, rollout.ReasonTakeoverUnverified, rollout.ReasonKubernetesAPIOutage,
		ReasonConflictingSet, ReasonClusterNotFound, ReasonSourceNotAllowed,
		ReasonInvalidConfiguration, ReasonSnapshotNotFound, reasonSecretNotFound, reasonSecretInvalid,
	} {
		assert.True(t, stallReasons[r], r)
	}
}

func TestActionMetrics(t *testing.T) {
	m := NewMetrics(prometheus.NewRegistry())
	m.action("c1", rollout.ActionDryRun, time.Second, nil)
	m.action("c1", rollout.ActionDryRun, time.Second, fmt.Errorf("apply: %w", talos.ErrRejected))
	m.action("c1", rollout.ActionUpgrade, time.Minute, talos.ErrUpgradeFailed)
	m.action("c1", rollout.ActionReboot, time.Second, errors.New("boom"))

	count := func(action rollout.ActionType, result string) float64 {
		return testutil.ToFloat64(m.actions.WithLabelValues("c1", string(action), result))
	}
	assert.Equal(t, 1.0, count(rollout.ActionDryRun, resultSuccess))
	assert.Equal(t, 1.0, count(rollout.ActionDryRun, resultRejected))
	assert.Equal(t, 1.0, count(rollout.ActionUpgrade, resultRejected))
	assert.Equal(t, 1.0, count(rollout.ActionReboot, resultError))
	assert.Equal(t, 4, testutil.CollectAndCount(m.actionDuration))
}

type erroringTalos struct {
	talos.Client
	err error
}

func (e erroringTalos) MachineConfig(context.Context, string) ([]byte, error)   { return nil, e.err }
func (e erroringTalos) PersistedConfig(context.Context, string) ([]byte, error) { return nil, e.err }
func (e erroringTalos) Reboot(context.Context, string) error                    { return e.err }
func (e erroringTalos) MetaValue(context.Context, string, uint8) (string, bool, error) {
	return "", false, e.err
}
func (e erroringTalos) WriteMeta(context.Context, string, uint8, []byte) error { return e.err }

func TestTalosMetrics(t *testing.T) {
	m := NewMetrics(prometheus.NewRegistry())
	ctx := context.Background()

	_, _ = m.instrumentTalos(erroringTalos{err: fmt.Errorf("dial: %w", talos.ErrUnreachable)}, "c1").MachineConfig(ctx, "n")
	_, _ = m.instrumentTalos(erroringTalos{err: talos.ErrNotPersisted}, "c1").PersistedConfig(ctx, "n")
	_ = m.instrumentTalos(erroringTalos{err: errors.New("boom")}, "c1").Reboot(ctx, "n")
	_ = m.instrumentTalos(erroringTalos{}, "c1").Reboot(ctx, "n")
	_, _, _ = m.instrumentTalos(erroringTalos{}, "c1").MetaValue(ctx, "n", 0x0e)
	_ = m.instrumentTalos(erroringTalos{err: errors.New("boom")}, "c1").WriteMeta(ctx, "n", 0x0e, nil)

	assert.Equal(t, 1.0, testutil.ToFloat64(m.talosRequests.WithLabelValues("c1", "MachineConfig")))
	assert.Equal(t, 2.0, testutil.ToFloat64(m.talosRequests.WithLabelValues("c1", "Reboot")))
	assert.Equal(t, 1.0, testutil.ToFloat64(m.talosErrors.WithLabelValues("c1", "MachineConfig", talosErrUnreachable)))
	assert.Equal(t, 1.0, testutil.ToFloat64(m.talosErrors.WithLabelValues("c1", "Reboot", talosErrOther)))
	assert.Equal(t, 1.0, testutil.ToFloat64(m.talosRequests.WithLabelValues("c1", "MetaValue")))
	assert.Equal(t, 1.0, testutil.ToFloat64(m.talosRequests.WithLabelValues("c1", "WriteMeta")))
	assert.Equal(t, 1.0, testutil.ToFloat64(m.talosErrors.WithLabelValues("c1", "WriteMeta", talosErrOther)))
	// A missing persisted configuration is an answer, not an error.
	assert.Equal(t, 3, testutil.CollectAndCount(m.talosErrors))
	assert.Nil(t, m.instrumentTalos(nil, "c1"))
}

// The tests below run the real Decide through the reconciler, and check that
// each event an operator routes to an alert is raised, and that the gauges
// follow.

func TestEventApprovalRequired(t *testing.T) {
	f := newFixture(t)
	f.nodes[1].Tokenized = []byte("cfg-w1-reboot")
	f.fetcher.set("rev1", f.nodes)
	f.realDecide()

	set := f.runUntil(20, 10*time.Second, nodePhase(v1alpha1.NodeAwaitingApproval, "w1"))
	require.Equal(t, v1alpha1.NodeAwaitingApproval, nodeStatus(set, "w1").Phase)
	evs := f.events()
	assert.True(t, hasEvent(evs, "Normal "+rollout.ReasonApprovalRequired+" approve rollout digest "+f.desiredDigest()))
	assert.Equal(t, 1.0, gaugeValueFor(t, f, f.r.Metrics.approvalRequired))
	assert.Equal(t, 1.0, gaugeValueFor(t, f, f.r.Metrics.rolloutPhase, labelPhase, "AwaitingApproval"))

	// The event is raised once per wait, not on every reconcile.
	for range 3 {
		f.advance(time.Minute)
		f.mustReconcile()
	}
	assert.False(t, hasEvent(f.events(), "Normal "+rollout.ReasonApprovalRequired))
}

func TestEventPaused(t *testing.T) {
	f := newFixture(t)
	f.r.ControllerNodeName = "w1"
	f.needsRebootOn(0)
	f.realDecide()

	set := f.runUntil(20, 20*time.Second, stalledWith(rollout.ReasonSingleControlPlane))
	require.Equal(t, v1alpha1.NodePaused, nodeStatus(set, "cp1").Phase)
	assert.True(t, hasEvent(f.events(), "Warning "+rollout.ReasonSingleControlPlane+" cp1: "))
	assert.Equal(t, 1.0, gaugeValueFor(t, f, f.r.Metrics.stalled, labelReason, rollout.ReasonSingleControlPlane))
	assert.Equal(t, 1.0, gaugeValueFor(t, f, f.r.Metrics.rolloutPhase, labelPhase, "Paused"))

}

func TestEventCompleted(t *testing.T) {
	f := newFixture(t)
	f.talos.nodes[workerAddr].set([]byte("old"))
	f.realDecide()

	set := f.runUntil(30, 10*time.Second, completed)
	require.Equal(t, v1alpha1.RolloutCompleted, rolloutPhase(t, set))
	assert.True(t, hasEvent(f.events(), "Normal "+rollout.ReasonRolloutCompleted+" revision rev1 applied"))
	assert.Equal(t, 0, testutil.CollectAndCount(f.r.Metrics.stalled))
	assert.Equal(t, 0, testutil.CollectAndCount(f.r.Metrics.nodeDisrupted))
	assert.Equal(t, 1.0, gaugeValueFor(t, f, f.r.Metrics.rolloutPhase, labelPhase, "Completed"))
	assert.Equal(t, 0.0, gaugeValueFor(t, f, f.r.Metrics.nodesOutOfSync))
	assert.InDelta(t, float64(f.clock().Unix()), gaugeValueFor(t, f, f.r.Metrics.lastSuccess), 1)
	for _, a := range []rollout.ActionType{rollout.ActionDryRun, rollout.ActionApplyTry, rollout.ActionCommit} {
		assert.Positive(t, testutil.ToFloat64(f.r.Metrics.actions.WithLabelValues(clusterName, string(a), resultSuccess)), a)
	}
}

func TestEventNodeFailedAndDisruptedGauge(t *testing.T) {
	f := newFixture(t)
	f.needsRebootOn(1)
	f.realDecide()
	var sawDisrupted bool
	f.talos.onReboot = func(n *fakeTalosNode) {
		n.unreachable = true
		f.kube.setNode("w1", kubernetes.NodeState{Exists: true, Unschedulable: true})
	}

	for range 80 {
		f.mustReconcile()
		set := f.get(setName)
		if nodeStatus(set, "w1").Phase == v1alpha1.NodeRebooting {
			sawDisrupted = sawDisrupted || gaugeValueFor(t, f, f.r.Metrics.nodeDisrupted, labelNode, "w1") == 1
		}
		if nodeStatus(set, "w1").Phase == v1alpha1.NodeFailed {
			break
		}
		f.advance(time.Minute)
	}
	assert.True(t, sawDisrupted, "a rebooting node is reported as disrupted")
	assert.True(t, hasEvent(f.events(), "Warning "+rollout.ReasonNodeFailed+" w1: "))
	assert.Equal(t, 1.0, gaugeValueFor(t, f, f.r.Metrics.nodes, labelPhase, "Failed"))
	assert.Equal(t, 1.0, gaugeValueFor(t, f, f.r.Metrics.stalled, labelReason, rollout.ReasonNodeFailed))
	assert.Equal(t, 0, testutil.CollectAndCount(f.r.Metrics.nodeDisrupted), "a failed node is not disrupted on purpose")
	assert.Positive(t, testutil.ToFloat64(f.r.Metrics.talosErrors.WithLabelValues(clusterName, "MachineConfig", talosErrUnreachable)))
}

func TestEventStalledEarlyExit(t *testing.T) {
	f := newFixture(t)
	f.setStatus(func(st *v1alpha1.MachineConfigSetStatus) {
		st.Rollout = &v1alpha1.RolloutStatus{Revision: "rev1", Digest: f.desiredDigest(), SnapshotName: "gone", Phase: v1alpha1.RolloutProgressing}
	})
	f.fetcher.set("rev2", f.nodes)

	f.mustReconcile()
	evs := f.events()
	assert.True(t, hasEvent(evs, "Warning "+ReasonSnapshotNotFound+" The snapshot of the rollout of rev1 is missing"))
	assert.Equal(t, 1.0, gaugeValueFor(t, f, f.r.Metrics.stalled, labelReason, ReasonSnapshotNotFound))

	// The same stall raises no second event.
	f.mustReconcile()
	assert.False(t, slicesHasReason(f.events(), ReasonSnapshotNotFound))
}

func TestSourceNotReadyGauge(t *testing.T) {
	f := newFixture(t)
	f.mustReconcile()
	assert.Equal(t, 1.0, gaugeValueFor(t, f, f.r.Metrics.sourceReady))
	f.fetcher.err = source.ErrNotReady
	f.mustReconcile()
	assert.Equal(t, 0.0, gaugeValueFor(t, f, f.r.Metrics.sourceReady))
	assert.Empty(t, f.events(), "a source that is not ready is transient and raises no event")
}

func gaugeValueFor(t *testing.T, f *fixture, v *prometheus.GaugeVec, extra ...string) float64 {
	t.Helper()
	labels := prometheus.Labels{labelSetNamespace: f.ns, labelSet: setName, labelCluster: clusterName}
	for i := 0; i+1 < len(extra); i += 2 {
		labels[extra[i]] = extra[i+1]
	}
	g, err := v.GetMetricWith(labels)
	require.NoError(t, err)
	return testutil.ToFloat64(g)
}

func slicesHasReason(evs []string, reason string) bool {
	for _, e := range evs {
		if strings.Contains(e, " "+reason+" ") {
			return true
		}
	}
	return false
}

// An install runs in the operation runner. It counts once, with the result
// of the call, and its start is not counted as a failure.
func TestOperationActionsAreMeasuredWhenTheyReturn(t *testing.T) {
	for name, tc := range map[string]struct {
		upgradeErr error
		result     string
	}{
		"success":  {result: resultSuccess},
		"rejected": {upgradeErr: fmt.Errorf("installer: %w", talos.ErrUpgradeFailed), result: resultRejected},
	} {
		t.Run(name, func(t *testing.T) {
			f := upgradeFixture(t)
			f.talos.nodes[workerAddr].upgradeErr = tc.upgradeErr
			f.decide.answer = withUpgrade(v1alpha1.NodeUpgrading, rollout.ActionUpgrade, rollout.Action{Type: rollout.ActionUpgrade, Node: "w1"})
			f.mustReconcile()
			f.finishOperations()

			count := func(result string) float64 {
				return testutil.ToFloat64(f.r.Metrics.actions.WithLabelValues(clusterName, string(rollout.ActionUpgrade), result))
			}
			assert.Equal(t, 1.0, count(tc.result))
			for _, other := range []string{resultSuccess, resultError, resultRejected} {
				if other != tc.result {
					assert.Equal(t, 0.0, count(other), other)
				}
			}
		})
	}
}
