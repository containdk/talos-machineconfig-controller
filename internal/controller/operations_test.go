package controller

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	"k8s.io/apimachinery/pkg/types"
	clocktesting "k8s.io/utils/clock/testing"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
	"github.com/containdk/talos-machineconfig-controller/internal/rollout"
	"github.com/containdk/talos-machineconfig-controller/internal/runner"
	"github.com/containdk/talos-machineconfig-controller/internal/talos"
)

// These tests cover the long Talos operations, the installer pull and the
// install, which run outside the reconcile that starts them.

func (f *fixture) setKey() types.NamespacedName {
	return types.NamespacedName{Namespace: f.ns, Name: setName}
}

// waitBlocked waits until n calls of op wait at the fake's gate.
func (f *fixture) waitBlocked(op string, n int) {
	f.t.Helper()
	require.Eventually(f.t, func() bool { return f.talos.waitingAt(op) == n }, 10*time.Second, time.Millisecond,
		"%d %s calls blocked", n, op)
}

func (f *fixture) lease() *coordinationv1.Lease {
	f.t.Helper()
	var l coordinationv1.Lease
	require.NoError(f.t, k8sClient.Get(f.ctx, client.ObjectKey{Namespace: f.ns, Name: leaseName(clusterName)}, &l))
	return &l
}

// controllerUpgradeFixture is a cluster where w1 needs the upgrade to
// v1.14.7 by the controller, the digest is approved and drains finish at
// once. cp1 runs v1.14.7 already.
func controllerUpgradeFixture(t *testing.T) *fixture {
	f := upgradeFixture(t)
	f.talos.nodes[cpAddr].version = "v1.14.7"
	f.realDecide()
	digest := f.desiredDigest()
	f.updateSet(func(s *v1alpha1.MachineConfigSet) {
		s.Spec.Rollout.TalosUpgrade = v1alpha1.TalosUpgradeController
		s.Spec.Rollout.ApprovedReboot = &v1alpha1.RebootApproval{Digest: digest}
	})
	f.kube.mu.Lock()
	f.kube.drain.Done = true
	f.kube.mu.Unlock()
	f.r.busyRetry = time.Millisecond
	return f
}

func upgradingW1(set *v1alpha1.MachineConfigSet) bool {
	n := nodeStatus(set, "w1")
	return n != nil && n.Phase == v1alpha1.NodeUpgrading
}

// Scenario 2: the install runs while reconciles return at once, status shows
// it with the progress Talos streams, and its result is recorded when it
// returns.
func TestUpgradeRunsOutsideTheReconcile(t *testing.T) {
	f := upgradeFixture(t)
	release := f.talos.block(opUpgrade)
	f.decide.answer = withUpgrade(v1alpha1.NodeUpgrading, rollout.ActionUpgrade, rollout.Action{Type: rollout.ActionUpgrade, Node: "w1"})

	done := make(chan struct{})
	go func() {
		defer close(done)
		f.mustReconcile()
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the reconcile waited for the install")
	}
	f.waitBlocked(opUpgrade, 1)

	// The next reconcile shows the install with its progress, tells Decide
	// it is in flight, and records no outcome.
	f.decide.answer = nil
	f.mustReconcile()
	assert.Equal(t, map[string][]rollout.ActionType{"w1": {rollout.ActionUpgrade}}, f.decide.last().InFlight)
	w1 := nodeStatus(f.get(setName), "w1")
	require.NotNil(t, w1.Operation)
	assert.Equal(t, string(rollout.ActionUpgrade), w1.Operation.Type)
	assert.Equal(t, "Upgrade running", w1.Operation.Progress)
	assert.False(t, w1.LastAction.Acknowledged)
	assert.Empty(t, w1.LastAction.Error)

	release()
	select {
	case k := <-f.r.operationDone:
		assert.Equal(t, setName, k.Object.GetName(), "a finished operation queues its set")
	case <-time.After(10 * time.Second):
		t.Fatal("no reconcile queued for the finished operation")
	}
	f.finishOperations()
	w1 = nodeStatus(f.get(setName), "w1")
	assert.True(t, w1.LastAction.Acknowledged)
	assert.Nil(t, w1.Operation)
	assert.Nil(t, f.decide.last().InFlight)
	assert.Empty(t, f.r.Runner.List(f.setKey()), "a recorded result is forgotten")
}

func TestPullsRunInParallelAndAreRecorded(t *testing.T) {
	f := upgradeFixture(t)
	release := f.talos.block(opPull)
	f.decide.answer = withUpgrade(v1alpha1.NodePreflight, "",
		rollout.Action{Type: rollout.ActionPullInstaller, Node: "cp1"},
		rollout.Action{Type: rollout.ActionPullInstaller, Node: "w1"})

	f.mustReconcile()
	f.waitBlocked(opPull, 2)
	f.decide.answer = nil
	f.mustReconcile()
	in := f.decide.last()
	assert.Equal(t, []rollout.ActionType{rollout.ActionPullInstaller}, in.InFlight["cp1"])
	assert.Equal(t, []rollout.ActionType{rollout.ActionPullInstaller}, in.InFlight["w1"])
	for _, name := range []string{"cp1", "w1"} {
		n := nodeStatus(f.get(setName), name)
		require.NotNil(t, n.Operation, name)
		assert.Equal(t, string(rollout.ActionPullInstaller), n.Operation.Type)
		assert.False(t, n.Upgrade.Pulled, name)
	}

	release()
	f.finishOperations()
	for _, name := range []string{"cp1", "w1"} {
		n := nodeStatus(f.get(setName), name)
		assert.True(t, n.Upgrade.Pulled, name)
		assert.Nil(t, n.Operation, name)
	}
}

func TestAResultOfAReplacedIntentIsNotRecorded(t *testing.T) {
	f := upgradeFixture(t)
	release := f.talos.block(opUpgrade)
	f.decide.answer = withUpgrade(v1alpha1.NodeUpgrading, rollout.ActionUpgrade, rollout.Action{Type: rollout.ActionUpgrade, Node: "w1"})
	f.mustReconcile()
	f.waitBlocked(opUpgrade, 1)

	// Decide moved the node on, say after a resume, while the install ran.
	f.setStatus(func(st *v1alpha1.MachineConfigSetStatus) {
		for i := range st.Nodes {
			if st.Nodes[i].Name == "w1" {
				st.Nodes[i].LastAction.Attempt = 2
			}
		}
	})
	f.decide.answer = nil
	f.mustReconcile()
	assert.Equal(t, []rollout.ActionType{rollout.ActionUpgrade}, f.decide.last().InFlight["w1"], "a running operation is in flight whatever its intent")

	release()
	f.finishOperations()
	w1 := nodeStatus(f.get(setName), "w1")
	assert.False(t, w1.LastAction.Acknowledged, "the result belongs to attempt 1")
	assert.Nil(t, f.decide.last().InFlight, "Decide may issue attempt 2")

	// The next operation in the slot replaces the kept result.
	f.decide.answer = func(in rollout.Input) rollout.Decision {
		return rollout.Decision{Status: in.Status, Actions: []rollout.Action{{Type: rollout.ActionUpgrade, Node: "w1"}}}
	}
	f.mustReconcile()
	f.finishOperations()
	assert.True(t, nodeStatus(f.get(setName), "w1").LastAction.Acknowledged)
	assert.Empty(t, f.r.Runner.List(f.setKey()))
}

// Scenario 1: a pull and an install that take longer than the disruption
// lease keep it, renewed by the operation's heartbeat even without a
// reconcile, so another set cannot take it.
func TestTheLeaseIsRenewedWhileAnInstallRuns(t *testing.T) {
	f := upgradeFixture(t)
	clk := clocktesting.NewFakeClock(f.clock())
	f.r.Clock = clk
	f.r.init()
	require.NoError(t, f.r.leases.acquire(f.ctx, clusterName, f.ns+"/"+setName))
	release := f.talos.block(opPull)
	f.decide.answer = withUpgrade(v1alpha1.NodeUpgrading, rollout.ActionUpgrade, rollout.Action{Type: rollout.ActionUpgrade, Node: "w1"})
	f.mustReconcile()
	f.waitBlocked(opPull, 1)
	require.Eventually(t, clk.HasWaiters, time.Second, time.Millisecond)

	// 40 minutes, well past the 15-minute lease, with no reconcile.
	for range 8 {
		f.advance(5 * time.Minute)
		clk.Step(5 * time.Minute)
		want := f.clock()
		require.Eventually(t, func() bool { return f.lease().Spec.RenewTime.Time.Equal(want) }, 10*time.Second, time.Millisecond,
			"renewed at %s", want)
	}
	assert.Equal(t, f.ns+"/"+setName, *f.lease().Spec.HolderIdentity)
	err := f.r.leases.acquire(f.ctx, clusterName, f.ns+"/other")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "is held by "+f.ns+"/"+setName)

	// After the operation no heartbeat renews the lease; only reconciles do.
	release()
	f.settleOperations()
	renewed := f.lease().Spec.RenewTime.Time
	f.advance(5 * time.Minute)
	clk.Step(5 * time.Minute)
	time.Sleep(20 * time.Millisecond)
	assert.True(t, renewed.Equal(f.lease().Spec.RenewTime.Time))
}

// The lease heartbeat never takes a lease the set does not hold.
func TestTheHeartbeatDoesNotTakeALease(t *testing.T) {
	f := upgradeFixture(t)
	clk := clocktesting.NewFakeClock(f.clock())
	f.r.Clock = clk
	f.r.init()
	require.NoError(t, f.r.leases.acquire(f.ctx, clusterName, f.ns+"/other"))
	f.talos.block(opPull)
	f.decide.answer = withUpgrade(v1alpha1.NodePreflight, "", rollout.Action{Type: rollout.ActionPullInstaller, Node: "w1"})
	f.mustReconcile()
	f.waitBlocked(opPull, 1)
	require.Eventually(t, clk.HasWaiters, time.Second, time.Millisecond)

	f.advance(5 * time.Minute)
	clk.Step(5 * time.Minute)
	time.Sleep(20 * time.Millisecond)
	assert.Equal(t, f.ns+"/other", *f.lease().Spec.HolderIdentity)
}

// Scenario 3, with the real Decide: an install that outlasts the reboot
// timeout and the lease is waited for, never issued again while it runs; a
// restart mid-install holds the rollout, and a resume repeats the install
// once, since the inactive slot is safe to install again; and the node
// reboots once.
func TestRestartMidInstallRepeatsTheInstallAndRebootsOnce(t *testing.T) {
	f := controllerUpgradeFixture(t)
	release := f.talos.block(opUpgrade)

	set := f.runUntil(60, 20*time.Second, upgradingW1)
	require.True(t, upgradingW1(set), "w1 reaches Upgrading; status %+v", set.Status.Nodes)
	f.waitBlocked(opUpgrade, 1)

	// 30 minutes of reconciles while the install runs: longer than the
	// reboot timeout and the lease.
	set = f.runUntil(30, time.Minute, func(*v1alpha1.MachineConfigSet) bool { return false })
	w1 := nodeStatus(set, "w1")
	assert.Equal(t, v1alpha1.NodeUpgrading, w1.Phase, w1.Message)
	assert.Equal(t, int32(1), w1.LastAction.Attempt)
	require.NotNil(t, w1.Operation)
	assert.Equal(t, "Upgrade running", w1.Operation.Progress)
	assert.Equal(t, f.ns+"/"+setName, *f.lease().Spec.HolderIdentity)

	f.restart()
	assert.Equal(t, 1, f.talos.cancelledAt(opUpgrade), "a stopped controller cancels its install")
	f.r.busyRetry = time.Millisecond
	f.waitBlocked(opUpgrade, 0)

	// The new controller cannot tell a restart from an outage that cut the
	// old one off mid-install, so it holds and sends nothing.
	before := count(f.talos.callLog(), "Upgrade "+workerAddr+" "+testInstallerPinned)
	set = f.runUntil(5, 20*time.Second, func(*v1alpha1.MachineConfigSet) bool { return false })
	require.NotNil(t, set.Status.Rollout.Hold, "a takeover mid-install holds; status %+v", set.Status.Rollout)
	assert.Equal(t, rollout.ReasonTakeoverUnverified, set.Status.Rollout.Hold.Reason)
	assert.Equal(t, before, count(f.talos.callLog(), "Upgrade "+workerAddr+" "+testInstallerPinned), "nothing is issued while held")
	assert.Equal(t, 0, f.talos.waitingAt(opUpgrade))

	// After a resume the unacknowledged install is repeated once.
	f.resume("after-restart")
	set = f.runUntil(10, 20*time.Second, func(*v1alpha1.MachineConfigSet) bool { return f.talos.waitingAt(opUpgrade) == 1 })
	f.waitBlocked(opUpgrade, 1)
	w1 = nodeStatus(set, "w1")
	assert.Equal(t, v1alpha1.NodeUpgrading, w1.Phase, w1.Message)
	assert.Equal(t, int32(2), w1.LastAction.Attempt)
	release()
	f.settleOperations()

	set = f.runUntil(200, 20*time.Second, completed)
	require.True(t, completed(set), "rollout completes; status %+v", set.Status.Nodes)
	assert.Equal(t, "v1.14.7", f.talos.node(workerAddr).version)
	calls := f.talos.callLog()
	assert.Equal(t, 1, count(calls, "Reboot "+workerAddr), "%v", calls)
	assert.Equal(t, 1, count(calls, "Upgrade "+workerAddr+" "+testInstallerPinned), "one install got through; %v", calls)
}

// A restart can leave an install running on the node, which refuses another
// while it runs. The repeat waits for it instead of spending attempts.
func TestAnInstallAlreadyRunningOnTheNodeIsWaitedFor(t *testing.T) {
	f := upgradeFixture(t)
	f.r.busyRetry = time.Millisecond
	f.talos.nodes[workerAddr].upgradeBusy = 3
	f.decide.answer = withUpgrade(v1alpha1.NodeUpgrading, rollout.ActionUpgrade, rollout.Action{Type: rollout.ActionUpgrade, Node: "w1"})

	f.mustReconcile()
	f.finishOperations()
	w1 := nodeStatus(f.get(setName), "w1")
	assert.True(t, w1.LastAction.Acknowledged, w1.LastAction.Error)
	assert.Equal(t, 4, count(f.talos.callLog(), "Upgrade "+workerAddr+" "+testInstallerPinned))
}

// The loss of leadership stops the runner: the running install is
// cancelled, and the stopped runner starts nothing more.
func TestLeadershipLossCancelsOperations(t *testing.T) {
	f := upgradeFixture(t)
	f.talos.block(opUpgrade)
	f.decide.answer = withUpgrade(v1alpha1.NodeUpgrading, rollout.ActionUpgrade, rollout.Action{Type: rollout.ActionUpgrade, Node: "w1"})
	f.mustReconcile()
	f.waitBlocked(opUpgrade, 1)

	ctx, lose := context.WithCancel(context.Background())
	stopped := make(chan error)
	go func() { stopped <- f.r.Runner.Start(ctx) }()
	lose()
	select {
	case err := <-stopped:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("the runner did not stop")
	}
	assert.Equal(t, 1, f.talos.cancelledAt(opUpgrade))
	assert.Equal(t, 0, f.talos.waitingAt(opUpgrade), "no call runs once the runner returned")

	// A reconcile still in flight on the old leader sends nothing to Talos.
	before := len(f.talos.callLog())
	f.decide.answer = withUpgrade(v1alpha1.NodeUpgrading, rollout.ActionUpgrade, rollout.Action{Type: rollout.ActionUpgrade, Node: "w1"})
	f.advance(time.Minute)
	f.mustReconcile()
	assert.Len(t, f.talos.callLog(), before)
	assert.Contains(t, nodeStatus(f.get(setName), "w1").LastAction.Error, runner.ErrStopped.Error())
}

func TestInstallRunning(t *testing.T) {
	assert.True(t, installRunning(&talos.APIError{Code: 9, Message: "another installation/upgrade is already in progress"}))
	assert.False(t, installRunning(&talos.APIError{Code: 9, Message: "something else"}))
	assert.False(t, installRunning(nil))
}

// In a manager, a finished operation queues its set at once, well before the
// set's requeue, and stopping the manager stops the runner.
func TestManagerQueuesFinishedOperationsAndStopsTheRunner(t *testing.T) {
	f := upgradeFixture(t)
	release := f.talos.block(opUpgrade)
	issued := false
	issue := withUpgrade(v1alpha1.NodeUpgrading, rollout.ActionUpgrade, rollout.Action{Type: rollout.ActionUpgrade, Node: "w1"})
	f.decide.answer = func(in rollout.Input) rollout.Decision {
		if issued {
			return rollout.Decision{Status: in.Status, RequeueAfter: time.Hour}
		}
		issued = true
		d := issue(in)
		d.RequeueAfter = time.Hour
		return d
	}

	mgr, err := ctrl.NewManager(testCfg, ctrl.Options{
		Scheme:     testScheme,
		Metrics:    metricsserver.Options{BindAddress: "0"},
		Controller: config.Controller{SkipNameValidation: ptr.To(true)},
		// The sets of other tests must not reach this test's Decide.
		Cache: cache.Options{DefaultNamespaces: map[string]cache.Config{f.ns: {}}},
	})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, SetupIndexes(ctx, mgr))
	f.r.Client = mgr.GetClient()
	f.r.APIReader = mgr.GetAPIReader()
	require.NoError(t, f.r.SetupWithManager(mgr))
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()

	f.waitBlocked(opUpgrade, 1)
	release()
	eventually(t, func() bool {
		la := nodeStatus(f.get(setName), "w1").LastAction
		return la != nil && la.Acknowledged
	})

	cancel()
	require.NoError(t, <-done)
	assert.ErrorIs(t, f.r.Runner.Run(runner.Key{Set: f.setKey(), Node: "w1", Action: "Upgrade", Intent: "x"}, runner.Op{}), runner.ErrStopped)
}
