package diff

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCompareKubernetesVersion(t *testing.T) {
	const root = "version: v1alpha1\nmachine:\n    type: controlplane\n"
	kubelet := func(image string) []byte {
		return []byte(root + "    kubelet:\n        image: " + image + "\n")
	}
	apiServer := func(image string) []byte {
		return []byte(root + "cluster:\n    apiServer:\n        image: " + image + "\n")
	}
	doc := func(kind, body string) []byte {
		return []byte(root + "---\napiVersion: v1alpha1\nkind: " + kind + "\n" + body)
	}

	tests := []struct {
		name    string
		desired []byte
		actual  []byte
		want    []Change
	}{
		{
			name:    "a newer kubelet",
			desired: kubelet("ghcr.io/siderolabs/kubelet:v1.36.0"),
			actual:  kubelet("ghcr.io/siderolabs/kubelet:v1.35.0"),
			want:    []Change{{Path: "machine.kubelet.image", Class: KubernetesVersion}},
		},
		{
			name:    "an older API server",
			desired: apiServer("registry.k8s.io/kube-apiserver:v1.35.0"),
			actual:  apiServer("registry.k8s.io/kube-apiserver:v1.36.0"),
			want:    []Change{{Path: "cluster.apiServer.image", Class: KubernetesVersion}},
		},
		{
			name:    "another registry for the same version stays live",
			desired: kubelet("mirror.example/kubelet:v1.35.0"),
			actual:  kubelet("ghcr.io/siderolabs/kubelet:v1.35.0"),
			want:    []Change{{Path: "machine.kubelet.image", Class: Live}},
		},
		{
			name:    "naming an image the node runs by default",
			desired: kubelet("ghcr.io/siderolabs/kubelet:v1.35.0"),
			actual:  []byte(root),
			want:    []Change{{Path: "machine.kubelet.image", Class: KubernetesVersion}},
		},
		{
			name:    "dropping an image",
			desired: []byte(root),
			actual:  apiServer("registry.k8s.io/kube-apiserver:v1.35.0"),
			want:    []Change{{Path: "cluster.apiServer.image", Class: KubernetesVersion}},
		},
		{
			name:    "the scheduler document",
			desired: doc("KubeSchedulerConfig", "image: registry.k8s.io/kube-scheduler:v1.36.0\n"),
			actual:  doc("KubeSchedulerConfig", "image: registry.k8s.io/kube-scheduler:v1.35.0\n"),
			want:    []Change{{Path: "KubeSchedulerConfig/image", Class: KubernetesVersion}},
		},
		{
			name:    "an added kubelet document with an image",
			desired: doc("KubeletConfig", "image: ghcr.io/siderolabs/kubelet:v1.36.0\n"),
			actual:  []byte(root),
			want:    []Change{{Path: "KubeletConfig", Class: KubernetesVersion}},
		},
		{
			name:    "a kubelet setting beside the image stays live",
			desired: []byte(root + "    kubelet:\n        image: ghcr.io/siderolabs/kubelet:v1.35.0\n        extraArgs:\n            v: \"2\"\n"),
			actual:  kubelet("ghcr.io/siderolabs/kubelet:v1.35.0"),
			want:    []Change{{Path: "machine.kubelet.extraArgs", Class: Live}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := Compare(tt.desired, tt.actual)
			require.NoError(t, err)
			assert.Equal(t, tt.want, res.Changes)
			assert.False(t, res.RequiresReboot(), "a version change is not a reboot")
		})
	}
}

func TestWorstRanksKubernetesVersionBetweenLiveAndReboot(t *testing.T) {
	assert.Equal(t, KubernetesVersion, worst(Live, KubernetesVersion))
	assert.Equal(t, Reboot, worst(KubernetesVersion, Reboot))
}
