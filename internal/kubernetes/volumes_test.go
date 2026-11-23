package kubernetes

import (
	"context"
	"testing"

	"github.com/neticdk/go-stdlib/assert"
	"github.com/neticdk/go-stdlib/require"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func attachment(name, node, pv string) *storagev1.VolumeAttachment {
	return &storagev1.VolumeAttachment{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: storagev1.VolumeAttachmentSpec{
			Attacher: "csi.example",
			NodeName: node,
			Source:   storagev1.VolumeAttachmentSource{PersistentVolumeName: &pv},
		},
	}
}

func claim(name, pv string) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: name},
		Spec:       corev1.PersistentVolumeClaimSpec{VolumeName: pv},
	}
}

func usesClaim(name string) func(*corev1.Pod) {
	return func(p *corev1.Pod) {
		p.Spec.Volumes = append(p.Spec.Volumes, corev1.Volume{
			Name:         name,
			VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: name}},
		})
	}
}

func TestDrainStepWaitsForVolumeDetachment(t *testing.T) {
	tests := []struct {
		name string
		objs []client.Object
		want DrainResult
	}{
		{
			name: "pods gone but a volume is still attached",
			objs: []client.Object{attachment("va-1", "n1", "pv-data")},
			want: DrainResult{AttachedVolumes: []string{"pv-data"}},
		},
		{
			name: "attachments on other nodes do not count",
			objs: []client.Object{attachment("va-1", "n2", "pv-data")},
			want: DrainResult{Done: true},
		},
		{
			name: "a volume used by a daemonset pod that stays does not count",
			objs: []client.Object{
				pod("ds", ownedBy("DaemonSet"), usesClaim("logs")),
				claim("logs", "pv-logs"),
				attachment("va-1", "n1", "pv-logs"),
			},
			want: DrainResult{Done: true},
		},
		{
			name: "volumes are not checked while pods remain",
			objs: []client.Object{pod("a", ownedBy("ReplicaSet")), attachment("va-1", "n1", "pv-data")},
			want: DrainResult{Remaining: 1},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			k, _ := newTestCluster(t, nil, tt.objs...)
			got, err := k.DrainStep(context.Background(), "n1")
			require.NoError(t, err)
			assert.Equal(t, got, tt.want)
		})
	}
}
