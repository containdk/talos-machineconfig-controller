package controller

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func upgrade(kind, name, phase string, suspended bool) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion(tupprAPIVersion)
	u.SetKind(kind)
	u.SetName(name)
	if suspended {
		u.SetAnnotations(map[string]string{tupprSuspendAnnotation: "true"})
	}
	if phase != "" {
		_ = unstructured.SetNestedField(u.Object, phase, "status", "phase")
	}
	return u
}

// errReader answers every list with one error.
type errReader struct {
	client.Reader
	err error
}

func (r errReader) List(context.Context, client.ObjectList, ...client.ListOption) error { return r.err }

func TestUpgradeHolds(t *testing.T) {
	tests := []struct {
		name string
		objs []client.Object
		want []string
	}{
		{name: "no upgrades", want: nil},
		{
			name: "talos upgrade in progress",
			objs: []client.Object{upgrade("TalosUpgrade", "cluster", "Upgrading", false)},
			want: []string{"tuppr TalosUpgrade cluster is in phase Upgrading"},
		},
		{
			name: "pending and maintenance window count as in progress",
			objs: []client.Object{
				upgrade("TalosUpgrade", "cluster", "Pending", false),
				upgrade("KubernetesUpgrade", "kubernetes", "MaintenanceWindow", false),
			},
			want: []string{
				"tuppr TalosUpgrade cluster is in phase Pending",
				"tuppr KubernetesUpgrade kubernetes is in phase MaintenanceWindow",
			},
		},
		{
			name: "completed, failed, phaseless and suspended do not hold",
			objs: []client.Object{
				upgrade("TalosUpgrade", "done", "Completed", false),
				upgrade("TalosUpgrade", "broken", "Failed", false),
				upgrade("TalosUpgrade", "new", "", false),
				upgrade("KubernetesUpgrade", "paused", "Upgrading", true),
			},
			want: nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// The fake client registers the unstructured tuppr kinds in its
			// scheme. Without a scheme of its own that is client-go's global one,
			// which event recorders of other tests read at the same time.
			c := fake.NewClientBuilder().WithScheme(runtime.NewScheme()).WithObjects(tt.objs...).Build()
			assert.Equal(t, upgradeHolds(context.Background(), c), tt.want)
		})
	}

	t.Run("a cluster without tuppr has no hold", func(t *testing.T) {
		rd := errReader{err: &meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: "tuppr.home-operations.com", Kind: "TalosUpgrade"}}}
		assert.Nil(t, upgradeHolds(context.Background(), rd))
	})
	t.Run("a listing that fails otherwise holds", func(t *testing.T) {
		rd := errReader{err: errors.New("connection refused")}
		got := upgradeHolds(context.Background(), rd)
		assert.Len(t, got, 2)
		assert.Contains(t, got[0], "could not be listed")
	})
}
