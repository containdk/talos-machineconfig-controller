package source

import (
	"context"
	"crypto/rand"
	"strings"
	"testing"

	"github.com/neticdk/go-stdlib/assert"
	"github.com/neticdk/go-stdlib/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
	"github.com/containdk/talos-machineconfig-controller/pkg/machineconfig"
)

const testDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func testSet(name string) *v1alpha1.MachineConfigSet {
	return &v1alpha1.MachineConfigSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: "talos-system", Name: name, UID: types.UID("uid-" + name)},
	}
}

func testSnapshot() Snapshot {
	return Snapshot{
		Revision: "main@sha1:abc",
		Nodes: []machineconfig.NodeConfig{
			{
				Node:      machineconfig.Node{Name: "w1", Role: machineconfig.RoleWorker, Zone: "a", Address: "10.0.0.2"},
				Tokenized: []byte("machine:\n  token: ${talos-secret:machine.token}\n"),
			},
			{
				Node:      machineconfig.Node{Name: "cp1", Role: machineconfig.RoleControlPlane, Address: "10.0.0.1"},
				Tokenized: []byte("machine:\n  type: controlplane\n"),
			},
		},
	}
}

func TestSnapshotRoundTrip(t *testing.T) {
	ctx := context.Background()
	scheme := testScheme(t)
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	store := NewSnapshotStore(c, scheme)
	owner := testSet("workload")

	name, err := store.Save(ctx, owner, testDigest, testSnapshot())
	require.NoError(t, err)
	assert.Equal(t, name, "workload-snapshot-0123456789ab")

	var cm corev1.ConfigMap
	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "talos-system", Name: name}, &cm))
	assert.Equal(t, cm.Labels[LabelMachineConfigSet], "workload")
	require.NotNil(t, cm.Immutable)
	assert.True(t, *cm.Immutable)
	require.Len(t, cm.OwnerReferences, 1)
	assert.Equal(t, cm.OwnerReferences[0].Name, "workload")
	assert.Equal(t, cm.OwnerReferences[0].Kind, "MachineConfigSet")
	require.NotNil(t, cm.OwnerReferences[0].Controller)
	assert.True(t, *cm.OwnerReferences[0].Controller)
	assert.ContainsKey(t, cm.BinaryData, SnapshotKey)
	assert.Empty(t, cm.Data)

	got, err := store.Load(ctx, "talos-system", name)
	require.NoError(t, err)
	assert.Equal(t, got.Revision, "main@sha1:abc")
	require.Len(t, got.Nodes, 2)
	assert.Equal(t, got.Nodes[0].Node.Name, "cp1")
	assert.True(t, sameSnapshot(got, new(testSnapshot())))

	require.NoError(t, store.Delete(ctx, "talos-system", name))
	_, err = store.Load(ctx, "talos-system", name)
	assert.ErrorIs(t, err, ErrSnapshotNotFound)
	assert.NoError(t, store.Delete(ctx, "talos-system", name))
}

func TestSnapshotSave(t *testing.T) {
	changedNode := testSnapshot()
	changedNode.Nodes[0].Node.Address = "10.0.0.9"
	changedConfig := testSnapshot()
	changedConfig.Nodes[1].Tokenized = []byte("other")
	changedRevision := testSnapshot()
	changedRevision.Revision = "main@sha1:def"
	reordered := testSnapshot()
	reordered.Nodes[0], reordered.Nodes[1] = reordered.Nodes[1], reordered.Nodes[0]
	big := make([]byte, maxSnapshotSize+1024)
	_, _ = rand.Read(big)
	tooLarge := Snapshot{Nodes: []machineconfig.NodeConfig{{Node: machineconfig.Node{Name: "n1"}, Tokenized: big}}}
	badName := Snapshot{Nodes: []machineconfig.NodeConfig{{Node: machineconfig.Node{Name: "../x"}}}}
	dupName := Snapshot{Nodes: []machineconfig.NodeConfig{{Node: machineconfig.Node{Name: "a"}}, {Node: machineconfig.Node{Name: "a"}}}}

	tests := []struct {
		name    string
		second  Snapshot
		digest  string
		wantErr error
		errText string
	}{
		{name: "identical save is idempotent", second: testSnapshot()},
		{name: "node order does not matter", second: reordered},
		{name: "different node", second: changedNode, wantErr: ErrSnapshotConflict},
		{name: "different config", second: changedConfig, wantErr: ErrSnapshotConflict},
		{name: "different revision", second: changedRevision, wantErr: ErrSnapshotConflict},
		{name: "too large", second: tooLarge, digest: "sha256:ffffffffffff0000", wantErr: ErrSnapshotTooLarge},
		{name: "node name escapes", second: badName, digest: "sha256:eeeeeeeeeeee", errText: "directory name"},
		{name: "duplicate node", second: dupName, digest: "sha256:dddddddddddd", errText: "duplicate"},
		{name: "bad digest", second: testSnapshot(), digest: "nodigest", errText: "not <algorithm>:<hex>"},
		{name: "short digest", second: testSnapshot(), digest: "sha256:abc", errText: "not <algorithm>:<hex>"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			scheme := testScheme(t)
			store := NewSnapshotStore(fake.NewClientBuilder().WithScheme(scheme).Build(), scheme)
			owner := testSet("workload")
			first, err := store.Save(ctx, owner, testDigest, testSnapshot())
			require.NoError(t, err)

			digest := tt.digest
			if digest == "" {
				digest = testDigest
			}
			name, err := store.Save(ctx, owner, digest, tt.second)
			switch {
			case tt.wantErr != nil:
				require.ErrorIs(t, err, tt.wantErr)
			case tt.errText != "":
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.errText)
			default:
				require.NoError(t, err)
				assert.Equal(t, name, first)
			}
		})
	}
}

func TestSnapshotLoadMissing(t *testing.T) {
	scheme := testScheme(t)
	store := NewSnapshotStore(fake.NewClientBuilder().WithScheme(scheme).Build(), scheme)
	_, err := store.Load(context.Background(), "talos-system", "gone")
	assert.ErrorIs(t, err, ErrSnapshotNotFound)
}

func TestSnapshotNames(t *testing.T) {
	long := strings.Repeat("a", 200) + "." + strings.Repeat("b", 52)
	tests := []struct {
		name      string
		set       string
		wantName  string
		wantLabel string
	}{
		{name: "short", set: "workload", wantName: "workload-snapshot-0123456789ab", wantLabel: "workload"},
		{
			name:      "longest set name",
			set:       long,
			wantName:  strings.Repeat("a", 200) + "." + strings.Repeat("b", 30) + "-snapshot-0123456789ab",
			wantLabel: strings.Repeat("a", 50) + "-" + snapshotLabelValue(long)[51:],
		},
		{
			name:      "truncation drops a trailing dot",
			set:       strings.Repeat("a", 230) + "." + strings.Repeat("b", 10),
			wantName:  strings.Repeat("a", 230) + "-snapshot-0123456789ab",
			wantLabel: strings.Repeat("a", 50) + "-" + snapshotLabelValue(strings.Repeat("a", 230) + "." + strings.Repeat("b", 10))[51:],
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			name, err := SnapshotName(tt.set, testDigest)
			require.NoError(t, err)
			assert.Equal(t, name, tt.wantName)
			assert.Empty(t, validation.IsDNS1123Subdomain(name))
			label := snapshotLabelValue(tt.set)
			assert.Equal(t, label, tt.wantLabel)
			assert.Empty(t, validation.IsValidLabelValue(label))
		})
	}
}
