package controller

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/neticdk/go-stdlib/assert"
	"github.com/neticdk/go-stdlib/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
	"github.com/containdk/talos-machineconfig-controller/internal/kubernetes"
	"github.com/containdk/talos-machineconfig-controller/internal/rollout"
	"github.com/containdk/talos-machineconfig-controller/internal/source"
	"github.com/containdk/talos-machineconfig-controller/internal/talos"
	"github.com/containdk/talos-machineconfig-controller/pkg/machineconfig"
)

const (
	setName     = "set1"
	clusterName = "c1"
	cpAddr      = "10.0.0.1"
	workerAddr  = "10.0.0.2"
)

type fixture struct {
	t       *testing.T
	ctx     context.Context
	ns      string
	r       *MachineConfigSetReconciler
	fetcher *fakeFetcher
	snaps   *fakeSnapshots
	talos   *fakeTalos
	kube    *fakeKube
	decide  *scriptedDecide
	rec     *events.FakeRecorder
	nodes   []machineconfig.NodeConfig

	mu  sync.Mutex
	now time.Time
}

func testNodes() []machineconfig.NodeConfig {
	return []machineconfig.NodeConfig{
		{Node: machineconfig.Node{Name: "cp1", Role: machineconfig.RoleControlPlane, Address: cpAddr}, Tokenized: []byte("cfg-cp1")},
		{Node: machineconfig.Node{Name: "w1", Role: machineconfig.RoleWorker, Address: workerAddr}, Tokenized: []byte("cfg-w1")},
	}
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{
		t:       t,
		ctx:     context.Background(),
		ns:      newNamespace(t),
		fetcher: &fakeFetcher{},
		snaps:   newFakeSnapshots(),
		talos:   newFakeTalos(),
		kube:    newFakeKube(),
		decide:  &scriptedDecide{},
		rec:     events.NewFakeRecorder(1000),
		nodes:   testNodes(),
		now:     time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC),
	}
	f.fetcher.set("rev1", f.nodes)
	// Both nodes start in sync.
	f.talos.nodes[cpAddr] = &fakeTalosNode{config: []byte("resolved:cfg-cp1"), bootID: "boot-cp1", etcdHealthy: true}
	f.talos.nodes[workerAddr] = &fakeTalosNode{config: []byte("resolved:cfg-w1"), bootID: "boot-w1"}
	f.talos.members = []talos.EtcdMember{{ID: 1, Hostname: "cp1"}}

	f.create(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "talosconfig-c1", Namespace: f.ns},
		Data:       map[string][]byte{"talosconfig": []byte("talosconfig")},
	})
	f.create(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "secrets-c1", Namespace: f.ns},
		Data: map[string][]byte{
			machineconfig.SecretKeyTalosSecrets:     []byte("talos"),
			machineconfig.SecretKeyBootstrapSecrets: []byte("bootstrap"),
		},
	})
	f.create(&v1alpha1.TalosCluster{
		ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: f.ns},
		Spec: v1alpha1.TalosClusterSpec{
			TalosconfigSecretRef: v1alpha1.SecretKeyReference{Name: "talosconfig-c1"},
			SecretsSecretRef:     v1alpha1.LocalObjectReference{Name: "secrets-c1"},
		},
	})
	f.createSet(setName, nil)

	f.r = &MachineConfigSetReconciler{
		Client:              k8sClient,
		Recorder:            f.rec,
		Fetcher:             f.fetcher,
		Snapshots:           f.snaps,
		Talos:               f.talos,
		Kubernetes:          f.kube,
		LoadDir:             fakeLoadDir,
		Resolve:             fakeResolve,
		Digest:              fakeDigest,
		Compare:             fakeCompare,
		Decide:              f.decide.Decide,
		ControllerNamespace: f.ns,
		ControllerNodeName:  "cp1",
		Now:                 f.clock,
	}
	return f
}

func (f *fixture) clock() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

func (f *fixture) advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = f.now.Add(d)
}

func (f *fixture) create(o client.Object) {
	f.t.Helper()
	require.NoError(f.t, k8sClient.Create(f.ctx, o))
}

func (f *fixture) createSet(name string, mutate func(*v1alpha1.MachineConfigSet)) {
	f.t.Helper()
	set := &v1alpha1.MachineConfigSet{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: f.ns},
		Spec: v1alpha1.MachineConfigSetSpec{
			ClusterRef: v1alpha1.LocalObjectReference{Name: clusterName},
			SourceRef:  v1alpha1.SourceReference{Kind: "GitRepository", Name: "repo"},
			Path:       "clusters/c1/.generated/talos",
		},
	}
	if mutate != nil {
		mutate(set)
	}
	f.create(set)
}

func (f *fixture) reconcile() (ctrl.Result, error) {
	return f.reconcileSet(setName)
}

func (f *fixture) reconcileSet(name string) (ctrl.Result, error) {
	return f.r.Reconcile(f.ctx, ctrl.Request{NamespacedName: client.ObjectKey{Namespace: f.ns, Name: name}})
}

func (f *fixture) mustReconcile() ctrl.Result {
	f.t.Helper()
	res, err := f.reconcile()
	require.NoError(f.t, err)
	return res
}

func (f *fixture) get(name string) *v1alpha1.MachineConfigSet {
	f.t.Helper()
	var set v1alpha1.MachineConfigSet
	require.NoError(f.t, k8sClient.Get(f.ctx, client.ObjectKey{Namespace: f.ns, Name: name}, &set))
	return &set
}

func (f *fixture) updateSet(mutate func(*v1alpha1.MachineConfigSet)) {
	f.t.Helper()
	set := f.get(setName)
	mutate(set)
	require.NoError(f.t, k8sClient.Update(f.ctx, set))
}

func (f *fixture) setStatus(mutate func(*v1alpha1.MachineConfigSetStatus)) {
	f.t.Helper()
	set := f.get(setName)
	mutate(&set.Status)
	require.NoError(f.t, k8sClient.Status().Update(f.ctx, set))
}

func (f *fixture) events() []string {
	var out []string
	for {
		select {
		case e := <-f.rec.Events:
			out = append(out, e)
		default:
			return out
		}
	}
}

// desiredDigest is the rollout digest of the fixture's nodes at their resolved content.
func (f *fixture) desiredDigest() string {
	var nodes []rollout.DesiredNode
	for _, n := range f.nodes {
		d, _ := fakeDigest(append([]byte("resolved:"), n.Tokenized...))
		nodes = append(nodes, rollout.DesiredNode{Name: n.Node.Name, Digest: d})
	}
	return RolloutDigest(nodes)
}

func condition(set *v1alpha1.MachineConfigSet, t string) *metav1.Condition {
	return meta.FindStatusCondition(set.Status.Conditions, t)
}

func hasEvent(evs []string, prefix string) bool {
	return slices.ContainsFunc(evs, func(e string) bool { return strings.HasPrefix(e, prefix) })
}

// progressing answers Decide with an active rollout on w1 and the given actions.
func progressing(actions ...rollout.Action) func(rollout.Input) rollout.Decision {
	return func(in rollout.Input) rollout.Decision {
		st := in.Status
		st.Rollout = &v1alpha1.RolloutStatus{
			Revision:    in.Desired.Revision,
			Digest:      in.Desired.Digest,
			Phase:       v1alpha1.RolloutProgressing,
			CurrentNode: "w1",
		}
		if in.Status.Rollout != nil {
			st.Rollout.SnapshotName = in.Status.Rollout.SnapshotName
		}
		st.Nodes = []v1alpha1.NodeStatus{{Name: "cp1", Phase: v1alpha1.NodeInSync}, {Name: "w1", Phase: v1alpha1.NodeApplying}}
		return rollout.Decision{Status: st, Actions: actions, RequeueAfter: time.Minute}
	}
}

func TestReconcileObservesAndPassesInput(t *testing.T) {
	f := newFixture(t)
	f.talos.nodes[workerAddr].unreachable = true

	res := f.mustReconcile()
	assert.Equal(t, res.RequeueAfter, 10*time.Minute)

	in := f.decide.last()
	assert.Equal(t, in.Desired.Revision, "rev1")
	assert.Equal(t, in.Desired.Digest, f.desiredDigest())
	assert.Equal(t, in.Budget, 1)
	assert.Len(t, in.Desired.Nodes, 2)

	cp := in.Nodes["cp1"]
	assert.True(t, cp.TalosReachable)
	assert.True(t, cp.InSync)
	assert.True(t, cp.TalosHealthy)
	assert.True(t, cp.EtcdMember)
	assert.True(t, cp.EtcdHealthy)
	assert.True(t, cp.KubeReady)
	assert.Equal(t, cp.BootID, "boot-cp1")

	w := in.Nodes["w1"]
	assert.False(t, w.TalosReachable)
	assert.False(t, w.InSync)

	assert.Equal(t, in.Cluster.EtcdMembers, 1)
	assert.Equal(t, in.Cluster.EtcdHealthyMembers, 1)
	assert.True(t, in.Cluster.ChecksPassing)
	// The TalosCluster has no kubeconfig, so it is the cluster the controller runs in.
	assert.Equal(t, in.Cluster.ControllerNode, "cp1")
	assert.False(t, in.Cluster.HoldsLease)

	set := f.get(setName)
	assert.Equal(t, set.Status.ObservedGeneration, set.Generation)
	c := condition(set, v1alpha1.ConditionSourceReady)
	require.NotNil(t, c)
	assert.Equal(t, c.Status, metav1.ConditionTrue)
	assert.Equal(t, c.Reason, ReasonArtifactReady)
}

func TestNeedsRebootObserved(t *testing.T) {
	f := newFixture(t)
	f.nodes[1].Tokenized = []byte("cfg-w1-reboot")
	f.fetcher.set("rev1", f.nodes)

	f.mustReconcile()
	w := f.decide.last().Nodes["w1"]
	assert.True(t, w.TalosReachable)
	assert.False(t, w.InSync)
	assert.True(t, w.NeedsReboot)
	assert.Equal(t, w.RebootPaths, []string{"machine.install.disk"})
}

func TestStatusPatchedBeforeActions(t *testing.T) {
	f := newFixture(t)
	f.talos.nodes[workerAddr].config = []byte("old")
	f.decide.answer = progressing(rollout.Action{Type: rollout.ActionApplyNoReboot, Node: "w1"})

	var seen *v1alpha1.RolloutStatus
	f.talos.onApply = func() {
		seen = f.get(setName).Status.Rollout
	}

	res := f.mustReconcile()
	assert.Equal(t, res.RequeueAfter, time.Minute)
	require.NotNil(t, seen, "status must be persisted before the apply runs")
	assert.Equal(t, seen.Phase, v1alpha1.RolloutProgressing)
	assert.Equal(t, seen.Digest, f.desiredDigest())
	assert.Contains(t, f.talos.callLog(), "Apply 10.0.0.2 NoReboot")
	assert.Equal(t, string(f.talos.nodes[workerAddr].config), "resolved:cfg-w1")
}

func TestActionsStopAtFirstError(t *testing.T) {
	f := newFixture(t)
	f.talos.applyErr = errors.New("boom")
	f.decide.answer = progressing(
		rollout.Action{Type: rollout.ActionApplyStaged, Node: "w1"},
		rollout.Action{Type: rollout.ActionReboot, Node: "w1"},
	)

	res := f.mustReconcile()
	assert.Equal(t, res.RequeueAfter, actionRetryInterval)
	calls := f.talos.callLog()
	assert.Contains(t, calls, "Apply 10.0.0.2 Staged")
	assert.NotContains(t, calls, "Reboot 10.0.0.2")
	assert.True(t, hasEvent(f.events(), "Warning ActionFailed ApplyStaged on w1 failed: boom"))

	// The next reconcile writes the error into the node's message.
	f.talos.applyErr = nil
	f.decide.answer = progressing()
	f.mustReconcile()
	var msg string
	for _, n := range f.get(setName).Status.Nodes {
		if n.Name == "w1" {
			msg = n.Message
		}
	}
	assert.Equal(t, msg, "ApplyStaged on w1 failed: boom")
}

func TestPinSavesSnapshotUnderRecordedName(t *testing.T) {
	f := newFixture(t)
	f.decide.answer = progressing(rollout.Action{Type: rollout.ActionPin})

	f.mustReconcile()
	want, err := source.SnapshotName(setName, f.desiredDigest())
	require.NoError(t, err)
	assert.Equal(t, f.get(setName).Status.Rollout.SnapshotName, want)
	snap, err := f.snaps.Load(f.ctx, f.ns, want)
	require.NoError(t, err)
	assert.Equal(t, snap.Revision, "rev1")
	assert.Len(t, snap.Nodes, 2)
}

func TestUnpinDeletesPreviousSnapshot(t *testing.T) {
	f := newFixture(t)
	name, err := f.snaps.Save(f.ctx, f.get(setName), f.desiredDigest(), source.Snapshot{Revision: "rev1", Nodes: f.nodes})
	require.NoError(t, err)
	f.setStatus(func(st *v1alpha1.MachineConfigSetStatus) {
		st.Rollout = &v1alpha1.RolloutStatus{Revision: "rev1", Digest: f.desiredDigest(), SnapshotName: name, Phase: v1alpha1.RolloutProgressing}
	})
	f.decide.answer = func(in rollout.Input) rollout.Decision {
		st := in.Status
		st.Rollout = st.Rollout.DeepCopy()
		st.Rollout.Phase = v1alpha1.RolloutCompleted
		st.Rollout.SnapshotName = ""
		return rollout.Decision{Status: st, Actions: []rollout.Action{{Type: rollout.ActionUnpin}}}
	}

	f.mustReconcile()
	assert.Equal(t, f.snaps.deletes, []string{name})
}

func TestActiveRolloutUsesSnapshot(t *testing.T) {
	f := newFixture(t)
	name, err := f.snaps.Save(f.ctx, f.get(setName), f.desiredDigest(), source.Snapshot{Revision: "rev1", Nodes: f.nodes})
	require.NoError(t, err)
	f.setStatus(func(st *v1alpha1.MachineConfigSetStatus) {
		st.Rollout = &v1alpha1.RolloutStatus{Revision: "rev1", Digest: f.desiredDigest(), SnapshotName: name, Phase: v1alpha1.RolloutPaused}
	})
	f.fetcher.set("rev2", nil)
	createGitRepository(t, f.ns, "repo", "rev2")

	f.mustReconcile()
	assert.Equal(t, f.fetcher.count(), 0)
	in := f.decide.last()
	assert.Equal(t, in.Desired.Revision, "rev1")
	assert.Equal(t, in.Desired.Digest, f.desiredDigest())
	c := condition(f.get(setName), v1alpha1.ConditionSourceReady)
	require.NotNil(t, c)
	assert.Equal(t, c.Reason, reasonWaitingForRollout)
	assert.Contains(t, c.Message, "rev2 waits")
}

func TestMissingSnapshot(t *testing.T) {
	t.Run("source moved on stalls", func(t *testing.T) {
		f := newFixture(t)
		f.setStatus(func(st *v1alpha1.MachineConfigSetStatus) {
			st.Rollout = &v1alpha1.RolloutStatus{Revision: "rev1", Digest: f.desiredDigest(), SnapshotName: "gone", Phase: v1alpha1.RolloutProgressing}
		})
		f.fetcher.set("rev2", f.nodes)

		res := f.mustReconcile()
		assert.Equal(t, res.RequeueAfter, defaultInterval)
		assert.Equal(t, f.decide.calls(), 0)
		set := f.get(setName)
		c := condition(set, v1alpha1.ConditionStalled)
		require.NotNil(t, c)
		assert.Equal(t, c.Status, metav1.ConditionTrue)
		assert.Equal(t, c.Reason, ReasonSnapshotNotFound)
		assert.Equal(t, condition(set, v1alpha1.ConditionReady).Status, metav1.ConditionFalse)
	})

	t.Run("same revision re-pins", func(t *testing.T) {
		f := newFixture(t)
		f.setStatus(func(st *v1alpha1.MachineConfigSetStatus) {
			st.Rollout = &v1alpha1.RolloutStatus{Revision: "rev1", Digest: f.desiredDigest(), SnapshotName: "gone", Phase: v1alpha1.RolloutProgressing}
		})

		f.mustReconcile()
		assert.Equal(t, f.decide.calls(), 1)
		want, _ := source.SnapshotName(setName, f.desiredDigest())
		assert.Equal(t, f.get(setName).Status.Rollout.SnapshotName, want)
		_, err := f.snaps.Load(f.ctx, f.ns, want)
		assert.NoError(t, err)
	})
}

func TestSourceNotReady(t *testing.T) {
	f := newFixture(t)
	f.fetcher.err = source.ErrNotReady

	res := f.mustReconcile()
	assert.Equal(t, res.RequeueAfter, waitInterval)
	assert.Equal(t, f.decide.calls(), 0)
	set := f.get(setName)
	c := condition(set, v1alpha1.ConditionSourceReady)
	require.NotNil(t, c)
	assert.Equal(t, c.Status, metav1.ConditionFalse)
	assert.Equal(t, c.Reason, ReasonArtifactNotReady)
	assert.Nil(t, condition(set, v1alpha1.ConditionStalled))
}

func TestConflictingSets(t *testing.T) {
	f := newFixture(t)
	f.createSet("set2", nil)

	res, err := f.reconcileSet("set2")
	require.NoError(t, err)
	assert.Equal(t, res.RequeueAfter, defaultInterval)
	assert.Equal(t, f.decide.calls(), 0)
	c := condition(f.get("set2"), v1alpha1.ConditionStalled)
	require.NotNil(t, c)
	assert.Equal(t, c.Reason, ReasonConflictingSet)
	assert.Contains(t, c.Message, setName)

	f.mustReconcile()
	assert.Equal(t, f.decide.calls(), 1)
	assert.Nil(t, condition(f.get(setName), v1alpha1.ConditionStalled))
}

func TestLeaseThroughReconcile(t *testing.T) {
	f := newFixture(t)
	f.decide.answer = func(in rollout.Input) rollout.Decision {
		d := progressing()(in)
		if !in.Cluster.HoldsLease {
			d.Actions = []rollout.Action{{Type: rollout.ActionAcquireLease}}
		}
		return d
	}

	// Another set holds a valid lease.
	other := &leaseManager{client: k8sClient, reader: k8sClient, namespace: f.ns, duration: DefaultLeaseDuration, now: f.clock}
	require.NoError(t, other.acquire(f.ctx, clusterName, "elsewhere/other"))

	f.mustReconcile()
	assert.False(t, f.decide.last().Cluster.HoldsLease)
	assert.True(t, hasEvent(f.events(), "Warning ActionFailed AcquireLease failed"))

	// Once it expires, this set takes it, and holds it on the next reconcile.
	f.advance(DefaultLeaseDuration + time.Second)
	f.mustReconcile()
	f.mustReconcile()
	assert.True(t, f.decide.last().Cluster.HoldsLease)

	f.decide.answer = func(in rollout.Input) rollout.Decision {
		return rollout.Decision{Status: in.Status, Actions: []rollout.Action{{Type: rollout.ActionReleaseLease}}}
	}
	f.mustReconcile()
	f.decide.answer = nil
	f.mustReconcile()
	assert.False(t, f.decide.last().Cluster.HoldsLease)
}

func TestLeaseManager(t *testing.T) {
	ns := newNamespace(t)
	ctx := context.Background()
	now := time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	l := &leaseManager{client: k8sClient, reader: k8sClient, namespace: ns, duration: 15 * time.Minute, now: clock}

	require.NoError(t, l.acquire(ctx, "c1", "ns/a"))
	held, err := l.holds(ctx, "c1", "ns/a")
	require.NoError(t, err)
	assert.True(t, held)
	held, err = l.holds(ctx, "c1", "ns/b")
	require.NoError(t, err)
	assert.False(t, held)

	assert.Error(t, l.acquire(ctx, "c1", "ns/b"))
	// Re-acquiring a held lease renews it.
	require.NoError(t, l.acquire(ctx, "c1", "ns/a"))
	// Release by a non-holder does nothing.
	require.NoError(t, l.release(ctx, "c1", "ns/b"))
	held, _ = l.holds(ctx, "c1", "ns/a")
	assert.True(t, held)

	mu.Lock()
	now = now.Add(16 * time.Minute)
	mu.Unlock()
	held, _ = l.holds(ctx, "c1", "ns/a")
	assert.False(t, held, "an expired lease is not held")
	require.NoError(t, l.acquire(ctx, "c1", "ns/b"))

	require.NoError(t, l.release(ctx, "c1", "ns/b"))
	lease, err := l.get(ctx, "c1")
	require.NoError(t, err)
	assert.Nil(t, lease)
	assert.Equal(t, leaseName("c1"), "talos-disruption-c1")
}

func TestApproval(t *testing.T) {
	t.Run("spec", func(t *testing.T) {
		f := newFixture(t)
		digest := f.desiredDigest()
		f.updateSet(func(s *v1alpha1.MachineConfigSet) {
			s.Spec.Rollout.ApprovedReboot = &v1alpha1.RebootApproval{Digest: digest}
		})
		f.mustReconcile()
		assert.Equal(t, f.decide.last().ApprovedDigest, digest)
		assert.False(t, hasEvent(f.events(), "Warning "+reasonBreakGlassApproval))
	})

	t.Run("annotation", func(t *testing.T) {
		f := newFixture(t)
		digest := f.desiredDigest()
		f.updateSet(func(s *v1alpha1.MachineConfigSet) {
			s.Annotations = map[string]string{v1alpha1.AnnotationApproveReboot: digest}
		})
		f.mustReconcile()
		assert.Equal(t, f.decide.last().ApprovedDigest, digest)
		assert.True(t, hasEvent(f.events(), "Warning "+reasonBreakGlassApproval+" break-glass approval used"))
	})

	t.Run("stale annotation", func(t *testing.T) {
		f := newFixture(t)
		stale := "sha256:" + strings.Repeat("0", 64)
		f.updateSet(func(s *v1alpha1.MachineConfigSet) {
			s.Annotations = map[string]string{v1alpha1.AnnotationApproveReboot: stale}
		})
		f.mustReconcile()
		assert.Equal(t, f.decide.last().ApprovedDigest, stale)
		assert.False(t, hasEvent(f.events(), "Warning "+reasonBreakGlassApproval))
	})
}

func TestResumeAnnotation(t *testing.T) {
	f := newFixture(t)
	f.mustReconcile()
	assert.False(t, f.decide.last().ResumeRequested)

	f.updateSet(func(s *v1alpha1.MachineConfigSet) {
		s.Annotations = map[string]string{v1alpha1.AnnotationResume: "2026-10-15T12:00:00Z"}
	})
	f.mustReconcile()
	assert.True(t, f.decide.last().ResumeRequested)
	assert.Equal(t, f.get(setName).Status.LastHandledResume, "2026-10-15T12:00:00Z")

	f.mustReconcile()
	assert.False(t, f.decide.last().ResumeRequested)
}

func TestSuspended(t *testing.T) {
	f := newFixture(t)
	f.updateSet(func(s *v1alpha1.MachineConfigSet) { s.Spec.Suspend = true })

	res := f.mustReconcile()
	assert.Equal(t, res, ctrl.Result{})
	assert.Equal(t, f.decide.calls(), 0)
	assert.Equal(t, f.fetcher.count(), 0)
	c := condition(f.get(setName), v1alpha1.ConditionReconciling)
	require.NotNil(t, c)
	assert.Equal(t, c.Status, metav1.ConditionFalse)
	assert.Equal(t, c.Reason, ReasonSuspended)
}

func TestMissingSecrets(t *testing.T) {
	f := newFixture(t)
	require.NoError(t, k8sClient.Delete(f.ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "secrets-c1", Namespace: f.ns}}))

	res := f.mustReconcile()
	assert.Equal(t, res.RequeueAfter, waitInterval)
	assert.Equal(t, f.decide.calls(), 0)
	set := f.get(setName)
	c := condition(set, v1alpha1.ConditionStalled)
	require.NotNil(t, c)
	assert.Equal(t, c.Reason, reasonSecretNotFound)
	assert.Contains(t, c.Message, "secrets-c1")
	assert.Equal(t, condition(set, v1alpha1.ConditionReady).Status, metav1.ConditionFalse)

	// Once the Secret is back, the stall clears and Decide runs with a clean slate.
	f.create(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "secrets-c1", Namespace: f.ns},
		Data: map[string][]byte{
			machineconfig.SecretKeyTalosSecrets:     []byte("talos"),
			machineconfig.SecretKeyBootstrapSecrets: []byte("bootstrap"),
		},
	})
	f.mustReconcile()
	assert.Equal(t, f.decide.calls(), 1)
	assert.Nil(t, meta.FindStatusCondition(f.decide.last().Status.Conditions, v1alpha1.ConditionStalled))
}

func TestMissingCluster(t *testing.T) {
	f := newFixture(t)
	require.NoError(t, k8sClient.Delete(f.ctx, &v1alpha1.TalosCluster{ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: f.ns}}))

	f.mustReconcile()
	c := condition(f.get(setName), v1alpha1.ConditionStalled)
	require.NotNil(t, c)
	assert.Equal(t, c.Reason, ReasonClusterNotFound)
}

func TestDrainResultFedBack(t *testing.T) {
	f := newFixture(t)
	f.kube.drain = kubernetes.DrainResult{Remaining: 1, BlockedBy: []string{"ns/pod"}}
	draining := func(actions ...rollout.Action) func(rollout.Input) rollout.Decision {
		return func(in rollout.Input) rollout.Decision {
			d := progressing(actions...)(in)
			d.Status.Nodes[1].Phase = v1alpha1.NodeDraining
			return d
		}
	}
	f.decide.answer = draining(rollout.Action{Type: rollout.ActionDrainStep, Node: "w1"})

	f.mustReconcile()
	assert.Contains(t, f.kube.callLog(), "DrainStep w1")
	f.mustReconcile()
	w := f.decide.last().Nodes["w1"]
	assert.False(t, w.DrainDone)
	assert.Equal(t, w.DrainBlockedBy, []string{"ns/pod"})

	// A node that leaves Draining forgets its result.
	f.decide.answer = progressing()
	f.mustReconcile()
	f.mustReconcile()
	assert.Nil(t, f.decide.last().Nodes["w1"].DrainBlockedBy)
}

func TestCordonOfCordonedNodeIsNotClaimed(t *testing.T) {
	f := newFixture(t)
	f.kube.cordoned["w1"] = true
	f.decide.answer = func(in rollout.Input) rollout.Decision {
		d := progressing(rollout.Action{Type: rollout.ActionCordon, Node: "w1"})(in)
		d.Status.Nodes[1].CordonedByController = true
		return d
	}

	f.mustReconcile()
	for _, n := range f.get(setName).Status.Nodes {
		if n.Name == "w1" {
			assert.False(t, n.CordonedByController)
		}
	}
}

func TestRolloutDigest(t *testing.T) {
	a := []rollout.DesiredNode{{Name: "b", Digest: "sha256:2"}, {Name: "a", Digest: "sha256:1"}}
	b := []rollout.DesiredNode{{Name: "a", Digest: "sha256:1"}, {Name: "b", Digest: "sha256:2"}}
	assert.Equal(t, RolloutDigest(a), RolloutDigest(b))
	assert.True(t, strings.HasPrefix(RolloutDigest(a), "sha256:"))
	assert.Len(t, RolloutDigest(a), len("sha256:")+64)
	assert.NotEqual(t, RolloutDigest(a), RolloutDigest(a[:1]))
}
