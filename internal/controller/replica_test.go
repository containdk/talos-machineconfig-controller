package controller

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
	"github.com/containdk/talos-machineconfig-controller/internal/rollout"
	"github.com/containdk/talos-machineconfig-controller/internal/runner"
)

func TestReplicaIdentityIsPerProcess(t *testing.T) {
	a, err := NewReplicaIdentity("pod-1")
	require.NoError(t, err)
	b, err := NewReplicaIdentity("pod-1")
	require.NoError(t, err)
	assert.NotEqual(t, a, b)
	assert.Contains(t, a, "pod-1_")
	assert.Equal(t, "pod-1", ReplicaPod(a))
	assert.Equal(t, "a", ReplicaPod("a"))
}

func TestReplicaLeadingSinceIsSetOnce(t *testing.T) {
	now := time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)
	r := &Replica{Now: func() time.Time { return now }}
	r.MarkLeading(now.Add(-time.Minute))
	r.MarkLeading(now)
	assert.Equal(t, now.Add(-time.Minute), r.LeadingSince())

	fresh := &Replica{Now: func() time.Time { return now }}
	assert.Equal(t, now, fresh.LeadingSince(), "the first reconcile marks it when the election did not")
}

func TestReplicaStandbys(t *testing.T) {
	ctx := context.Background()
	ns := newNamespace(t)
	now := time.Now()
	r := &Replica{Identity: "a_1", Pod: "a", Node: "n1", Namespace: ns, Client: k8sClient, Reader: k8sClient,
		LeaseDuration: 15 * time.Second, Now: func() time.Time { return now }}
	require.NoError(t, r.renew(ctx))

	presence := func(pod, holder, node string, renewed time.Time) {
		rt := metav1.NewMicroTime(renewed)
		require.NoError(t, k8sClient.Create(ctx, &coordinationv1.Lease{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "talos-replica-" + pod,
				Labels: map[string]string{labelReplica: "true"}, Annotations: map[string]string{annotationReplicaNode: node}},
			Spec: coordinationv1.LeaseSpec{HolderIdentity: new(holder), LeaseDurationSeconds: new(int32(15)), RenewTime: &rt},
		}))
	}
	presence("b", "b_1", "n2", now)
	presence("c", "c_1", "n1", now)                      // on the leader's node
	presence("d", "d_1", "n3", now.Add(-time.Minute))    // expired
	presence("e", "e_1", "n3", now.Add(-10*time.Minute)) // long expired, pruned

	got, err := r.Standbys(ctx, "n1")
	require.NoError(t, err)
	assert.Equal(t, []string{"b_1"}, got)

	var l coordinationv1.Lease
	assert.Error(t, k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: "talos-replica-e"}, &l), "long expired presence is deleted")
	assert.NoError(t, k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: "talos-replica-d"}, &l))

	require.NoError(t, k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: "talos-replica-a"}, &l))
	assert.Equal(t, "a_1", *l.Spec.HolderIdentity)
	assert.Equal(t, "n1", l.Annotations[annotationReplicaNode])
	require.NoError(t, r.withdraw())
	assert.Error(t, k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: "talos-replica-a"}, &l))
}

// The handover waits for another set mid-disruption, which Decide learns
// from Replica.Busy.
func TestReplicaInputNamesBusySets(t *testing.T) {
	f := newFixture(t)
	f.r.Replica = &Replica{Identity: "a_1", Pod: "a", Node: "cp1", Namespace: f.ns, Client: k8sClient, Reader: k8sClient, LeaseDuration: 15 * time.Second}
	f.createSet("other", func(s *v1alpha1.MachineConfigSet) { s.Spec.ClusterRef.Name = "c2" })
	other := f.get("other")
	other.Status.Nodes = []v1alpha1.NodeStatus{{Name: "x1", Phase: v1alpha1.NodeDraining}}
	require.NoError(t, k8sClient.Status().Update(f.ctx, other))

	f.mustReconcile()
	in := f.decide.last()
	assert.Equal(t, "a_1", in.Replica.Identity)
	// envtest is shared, so other tests' sets may be listed too.
	assert.Contains(t, in.Replica.Busy, f.ns+"/other")
	assert.NotContains(t, in.Replica.Busy, f.ns+"/"+setName)
	assert.Empty(t, in.Replica.Standbys)
	assert.False(t, in.Replica.LeadingSince.IsZero())
}

// A set whose Talos call runs in this process is busy as well: giving up
// leadership would cancel the call.
func TestReplicaInputNamesSetsWithOperationsRunning(t *testing.T) {
	f := newFixture(t)
	f.r.Replica = &Replica{Identity: "a_1", Pod: "a", Node: "cp1", Namespace: f.ns, Client: k8sClient, Reader: k8sClient, LeaseDuration: 15 * time.Second}
	f.createSet("other", func(s *v1alpha1.MachineConfigSet) { s.Spec.ClusterRef.Name = "c2" })
	f.r.init()
	otherKey := types.NamespacedName{Namespace: f.ns, Name: "other"}
	require.NoError(t, f.r.Runner.Run(runner.Key{Set: otherKey, Node: "x1", Action: string(rollout.ActionPullInstaller), Intent: "1/1"},
		runner.Op{Run: func(ctx context.Context, _ func(string)) error { <-ctx.Done(); return ctx.Err() }}))
	t.Cleanup(func() { f.r.Runner.CancelSet(otherKey) })

	f.mustReconcile()
	assert.Contains(t, f.decide.last().Replica.Busy, f.ns+"/other")

	f.r.Runner.CancelSet(otherKey)
	f.mustReconcile()
	assert.NotContains(t, f.decide.last().Replica.Busy, f.ns+"/other")
}

func TestOpenHandover(t *testing.T) {
	now := time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)
	lease := client.ObjectKey{Namespace: "ns", Name: "leader"}
	open := func() *v1alpha1.Handover {
		return &v1alpha1.Handover{Digest: "d", Node: "cp1", Leader: "pod-a_1", Successors: []string{"pod-b_1"},
			RecordedAt: metav1.NewTime(now.Add(-time.Second)), Deadline: metav1.NewTime(now.Add(time.Minute))}
	}
	tests := []struct {
		name   string
		edit   func(*v1alpha1.RolloutStatus)
		holder string
		want   bool
	}{
		{name: "open, lease released", want: true},
		{name: "open, held by the old leader", holder: "pod-a_1", want: true},
		{name: "open, held by a replica not named", holder: "pod-c_1", want: true},
		{name: "a successor took over", holder: "pod-b_1"},
		{name: "accepted", edit: func(r *v1alpha1.RolloutStatus) { r.Handover.AcceptedBy = "pod-b_1" }},
		{name: "deadline passed", edit: func(r *v1alpha1.RolloutStatus) { r.Handover.Deadline = metav1.NewTime(now) }},
		{name: "another pod's handover", edit: func(r *v1alpha1.RolloutStatus) { r.Handover.Leader = "pod-x_1" }},
		{name: "another rollout's handover", edit: func(r *v1alpha1.RolloutStatus) { r.Digest = "e" }},
		{name: "no handover", edit: func(r *v1alpha1.RolloutStatus) { r.Handover = nil }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ro := &v1alpha1.RolloutStatus{Digest: "d", Handover: open()}
			if tt.edit != nil {
				tt.edit(ro)
			}
			set := &v1alpha1.MachineConfigSet{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "s"}}
			set.Status.Rollout = ro
			objs := []client.Object{set}
			if tt.holder != "" {
				objs = append(objs, &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "leader"},
					Spec: coordinationv1.LeaseSpec{HolderIdentity: new(tt.holder)}})
			}
			c := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(objs...).Build()
			got, err := openHandover(context.Background(), c, "pod-a", lease, now)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got != nil)
		})
	}
}
