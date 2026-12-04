package controller

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
	"github.com/containdk/talos-machineconfig-controller/internal/rollout"
)

const testLeaderLease = 3 * time.Second

// replicaProcess is one controller process with its own manager, as a pod of
// the Deployment runs it.
type replicaProcess struct {
	replica *Replica
	mgr     ctrl.Manager
	cancel  context.CancelFunc
	// done is closed when the manager has stopped, and err is what it returned.
	done chan struct{}
	err  error
}

// startReplica starts a manager with leader election and a reconciler over
// the fixture's fakes, as process id on node. The pod is the part of id
// before its last underscore. Like the binary, the process waits for an open
// handover of its pod before it joins the election.
func (f *fixture) startReplica(id, node string) *replicaProcess {
	f.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	mgr, err := ctrl.NewManager(testCfg, ctrl.Options{
		Scheme:                        testScheme,
		Metrics:                       metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress:        "0",
		LeaderElection:                true,
		LeaderElectionID:              "tmc-" + f.ns,
		LeaderElectionNamespace:       f.ns,
		LeaderElectionReleaseOnCancel: true,
		LeaseDuration:                 new(testLeaderLease),
		RenewDeadline:                 new(2 * time.Second),
		RetryPeriod:                   new(200 * time.Millisecond),
		// Both processes run in one test binary, where controller names are global.
		Controller: config.Controller{SkipNameValidation: new(true)},
		Cache:      cache.Options{DefaultNamespaces: map[string]cache.Config{f.ns: {}}},
	})
	require.NoError(f.t, err)
	rep := &Replica{
		Identity: id, Pod: ReplicaPod(id), Node: node, Namespace: f.ns,
		Client: mgr.GetClient(), Reader: mgr.GetAPIReader(),
		LeaseDuration: testLeaderLease, StepDown: cancel,
	}
	require.NoError(f.t, mgr.Add(rep))
	require.NoError(f.t, SetupIndexes(ctx, mgr))
	r := &MachineConfigSetReconciler{
		Client:              mgr.GetClient(),
		APIReader:           mgr.GetAPIReader(),
		Recorder:            f.rec,
		Fetcher:             f.fetcher,
		Snapshots:           f.snaps,
		Talos:               f.talos,
		Kubernetes:          f.kube,
		LoadDir:             fakeLoadDir,
		Resolve:             fakeResolve,
		Digest:              fakeDigest,
		Version:             fakeVersion,
		InstallerImage:      fakeInstallerImage,
		KubernetesVersions:  fakeKubernetesVersions,
		Compare:             fakeCompare,
		Decide:              rollout.Decide,
		ControllerNamespace: f.ns,
		ControllerNodeName:  node,
		Replica:             rep,
	}
	require.NoError(f.t, r.SetupWithManager(mgr))
	p := &replicaProcess{replica: rep, mgr: mgr, cancel: cancel, done: make(chan struct{})}
	go func() {
		select {
		case <-mgr.Elected():
			rep.MarkLeading(time.Now())
		case <-ctx.Done():
		}
	}()
	go func() {
		defer close(p.done)
		lease := client.ObjectKey{Namespace: f.ns, Name: "tmc-" + f.ns}
		if p.err = AwaitHandover(ctx, mgr.GetAPIReader(), rep.Pod, lease, 200*time.Millisecond, client.InNamespace(f.ns)); p.err != nil {
			return
		}
		p.err = mgr.Start(ctx)
	}()
	f.t.Cleanup(func() {
		cancel()
		select {
		case <-p.done:
		case <-time.After(30 * time.Second):
		}
	})
	return p
}

// fastRollout keeps every wait of the rollout short, since the managers run
// on the real clock.
func (f *fixture) fastRollout() {
	f.updateSet(func(s *v1alpha1.MachineConfigSet) {
		s.Spec.Rollout.Cooldown = metav1.Duration{Duration: time.Millisecond}
		s.Spec.Rollout.HealthChecks.StabilizationPeriod = metav1.Duration{Duration: time.Millisecond}
		s.Spec.Rollout.HealthChecks.RebootStabilizationPeriod = metav1.Duration{Duration: time.Millisecond}
	})
}

// poke touches the set until ctx ends, so the managers reconcile it far more
// often than Decide's requeue hints ask for.
func (f *fixture) poke(ctx context.Context) {
	go func() {
		for i := 0; ; i++ {
			select {
			case <-ctx.Done():
				return
			case <-time.After(200 * time.Millisecond):
			}
			patch := fmt.Appendf(nil, `{"metadata":{"annotations":{"test.example/poke":"%d"}}}`, i)
			set := &v1alpha1.MachineConfigSet{ObjectMeta: metav1.ObjectMeta{Namespace: f.ns, Name: setName}}
			_ = k8sClient.Patch(ctx, set, client.RawPatch(types.MergePatchType, patch))
		}
	}()
}

// mergePatch patches the set while managers write its status, where an
// update could conflict.
func (f *fixture) mergePatch(patch string) {
	f.t.Helper()
	set := &v1alpha1.MachineConfigSet{ObjectMeta: metav1.ObjectMeta{Namespace: f.ns, Name: setName}}
	require.NoError(f.t, k8sClient.Patch(f.ctx, set, client.RawPatch(types.MergePatchType, []byte(patch))))
}

func (f *fixture) leaseExists(name string) bool {
	var l coordinationv1.Lease
	return k8sClient.Get(f.ctx, client.ObjectKey{Namespace: f.ns, Name: name}, &l) == nil
}

func waitElected(t *testing.T, p *replicaProcess) {
	t.Helper()
	select {
	case <-p.mgr.Elected():
	case <-time.After(30 * time.Second):
		t.Fatal("the replica was not elected")
	}
}

// Two managers in one process with their own identities: the leader runs on
// the worker the rollout reboots, records the handover and gives up
// leadership; the other replica takes over and reboots that node once.
func TestHandoverBetweenReplicas(t *testing.T) {
	f := newFixture(t)
	f.needsRebootOn(1)
	f.fastRollout()
	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)

	a := f.startReplica("a", "w1")
	waitElected(t, a)
	b := f.startReplica("b", "w2")
	require.Eventually(t, func() bool { return f.leaseExists("talos-replica-b") }, 30*time.Second, 100*time.Millisecond)

	f.mergePatch(`{"spec":{"mode":"Reconcile"}}`)
	f.poke(ctx)

	select {
	case <-a.done:
		require.NoError(t, a.err, "the leader stops after handing over")
	case <-time.After(60 * time.Second):
		t.Fatal("the leader did not hand over")
	}
	waitElected(t, b)
	require.Eventually(t, func() bool { return completed(f.get(setName)) }, 90*time.Second, 200*time.Millisecond)

	set := f.get(setName)
	assert.Nil(t, set.Status.Rollout.Handover, "the record is cleared once the node is done")
	assert.Nil(t, set.Status.Rollout.Hold)
	assert.Equal(t, 1, count(f.talos.callLog(), "Reboot "+workerAddr))
	assert.Equal(t, 1, count(f.kube.callLog(), "Cordon w1"))
	assert.False(t, f.kube.isCordoned("w1"))
	evs := f.events()
	assert.True(t, hasEvent(evs, "Normal "+rollout.ReasonHandingOver), evs)
	assert.True(t, hasEvent(evs, "Normal "+rollout.ReasonHandoverAccepted), evs)
	assert.False(t, f.leaseExists("talos-replica-a"), "a stopped replica withdraws its presence")
}

// A replica whose process started after the handover was recorded cannot
// tell it from one an outage interrupted, so it holds the rollout and
// touches no node until an operator resumes.
func TestHandoverToLateReplicaHolds(t *testing.T) {
	f := newFixture(t)
	f.needsRebootOn(1)
	f.fastRollout()
	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)

	// A standby the leader counts on, which never takes over.
	now := metav1.NewMicroTime(time.Now())
	f.create(&coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{Namespace: f.ns, Name: "talos-replica-b",
			Labels: map[string]string{labelReplica: "true"}, Annotations: map[string]string{annotationReplicaNode: "w2"}},
		Spec: coordinationv1.LeaseSpec{HolderIdentity: new("b"), LeaseDurationSeconds: new(int32(3600)), RenewTime: &now},
	})

	a := f.startReplica("a", "w1")
	waitElected(t, a)
	f.mergePatch(`{"spec":{"mode":"Reconcile"}}`)
	f.poke(ctx)
	select {
	case <-a.done:
		require.NoError(t, a.err)
	case <-time.After(60 * time.Second):
		t.Fatal("the leader did not hand over")
	}
	h := f.get(setName).Status.Rollout.Handover
	require.NotNil(t, h)
	assert.Equal(t, []string{"b"}, h.Successors)

	c := f.startReplica("c", "w2")
	waitElected(t, c)
	require.Eventually(t, func() bool { return stalledWith(rollout.ReasonHandoverUnverified)(f.get(setName)) },
		30*time.Second, 200*time.Millisecond)
	time.Sleep(2 * time.Second)
	set := f.get(setName)
	require.NotNil(t, set.Status.Rollout.Hold)
	assert.Equal(t, v1alpha1.RolloutPaused, set.Status.Rollout.Phase)
	assert.Contains(t, set.Status.Rollout.Hold.Message, "was not running when the handover was recorded")
	assert.Zero(t, count(f.talos.callLog(), "Reboot "+workerAddr))
	assert.Empty(t, f.kube.callLog(), "nothing is cordoned or drained while held")

	f.mergePatch(`{"metadata":{"annotations":{"` + v1alpha1.AnnotationResume + `":"1"}}}`)
	require.Eventually(t, func() bool { return completed(f.get(setName)) }, 90*time.Second, 200*time.Millisecond)
	assert.Equal(t, 1, count(f.talos.callLog(), "Reboot "+workerAddr))
}

// handOverFromA runs a leader, pod a on the worker the rollout reboots, until
// it has recorded a handover naming b_1, the presence of pod b on w2, and
// stopped. The standby process b_1 is not started.
func (f *fixture) handOverFromA(ctx context.Context) *v1alpha1.Handover {
	f.t.Helper()
	now := metav1.NewMicroTime(time.Now())
	f.create(&coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{Namespace: f.ns, Name: "talos-replica-b",
			Labels: map[string]string{labelReplica: "true"}, Annotations: map[string]string{annotationReplicaNode: "w2"}},
		Spec: coordinationv1.LeaseSpec{HolderIdentity: new("b_1"), LeaseDurationSeconds: new(int32(3600)), RenewTime: &now},
	})
	a := f.startReplica("a_1", "w1")
	waitElected(f.t, a)
	f.mergePatch(`{"spec":{"mode":"Reconcile"}}`)
	f.poke(ctx)
	select {
	case <-a.done:
		require.NoError(f.t, a.err)
	case <-time.After(60 * time.Second):
		f.t.Fatal("the leader did not hand over")
	}
	h := f.get(setName).Status.Rollout.Handover
	require.NotNil(f.t, h)
	require.Equal(f.t, []string{"b_1"}, h.Successors)
	return h
}

func elected(p *replicaProcess) bool {
	select {
	case <-p.mgr.Elected():
		return true
	default:
		return false
	}
}

// The leader's container restarts in the same pod as soon as it steps down,
// faster than the successor retries the released lease. The restarted
// process, with an identity the record does not name, stays out of the
// election, so the successor takes over and reboots the node once.
func TestRestartedLeaderLeavesItsHandoverToTheSuccessor(t *testing.T) {
	f := newFixture(t)
	f.needsRebootOn(1)
	f.fastRollout()
	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	h := f.handOverFromA(ctx)

	restarted := f.startReplica("a_2", "w1")
	time.Sleep(1500 * time.Millisecond)
	require.True(t, time.Now().Before(h.Deadline.Time), "the test must start the successor before the deadline")
	assert.False(t, elected(restarted), "the restarted process does not campaign during its own handover")
	set := f.get(setName)
	assert.Nil(t, set.Status.Rollout.Hold)
	assert.Empty(t, set.Status.Rollout.Handover.AcceptedBy)

	b := f.startReplica("b_1", "w2")
	waitElected(t, b)
	require.Eventually(t, func() bool { return completed(f.get(setName)) }, 90*time.Second, 200*time.Millisecond)

	set = f.get(setName)
	assert.Nil(t, set.Status.Rollout.Hold)
	assert.Nil(t, set.Status.Rollout.Handover, "the record is cleared once the node is done")
	assert.Equal(t, 1, count(f.talos.callLog(), "Reboot "+workerAddr))
	assert.True(t, hasEvent(f.events(), "Normal "+rollout.ReasonHandoverAccepted))
	assert.False(t, elected(restarted), "the successor keeps leadership")
	select {
	case <-restarted.done:
		t.Fatalf("the restarted process stopped: %v", restarted.err)
	default:
	}
}

// When no successor takes over by the deadline, the restarted process joins
// the election and holds the rollout, as any replica the record does not
// name does.
func TestRestartedLeaderHoldsAfterTheDeadline(t *testing.T) {
	f := newFixture(t)
	f.needsRebootOn(1)
	f.fastRollout()
	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	h := f.handOverFromA(ctx)

	restarted := f.startReplica("a_2", "w1")
	waitElected(t, restarted)
	assert.False(t, time.Now().Before(h.Deadline.Time), "the restarted process campaigned before the deadline")
	require.Eventually(t, func() bool { return stalledWith(rollout.ReasonHandoverUnverified)(f.get(setName)) },
		30*time.Second, 200*time.Millisecond)
	set := f.get(setName)
	require.NotNil(t, set.Status.Rollout.Hold)
	assert.Contains(t, set.Status.Rollout.Hold.Message, "was not running when the handover was recorded")
	assert.Zero(t, count(f.talos.callLog(), "Reboot "+workerAddr))
	assert.Empty(t, f.kube.callLog(), "nothing is cordoned or drained while held")
}
