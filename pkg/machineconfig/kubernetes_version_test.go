package machineconfig

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReadKubernetesVersions(t *testing.T) {
	tests := []struct {
		name string
		cfg  string
		want KubernetesVersions
	}{
		{
			name: "images in the v1alpha1 document",
			cfg: `version: v1alpha1
machine:
  type: controlplane
  kubelet:
    image: ghcr.io/siderolabs/kubelet:v1.35.2
cluster:
  apiServer:
    image: registry.k8s.io/kube-apiserver:v1.35.1
  controllerManager:
    image: registry.k8s.io/kube-controller-manager:v1.35.1
  scheduler:
    image: registry.k8s.io/kube-scheduler:v1.35.1
`,
			want: KubernetesVersions{Kubelet: "v1.35.2", APIServer: "v1.35.1", ControllerManager: "v1.35.1", Scheduler: "v1.35.1"},
		},
		{
			name: "images in the component documents",
			cfg: `version: v1alpha1
machine:
  type: controlplane
---
apiVersion: v1alpha1
kind: KubeletConfig
image: ghcr.io/siderolabs/kubelet:v1.35.0
---
apiVersion: v1alpha1
kind: KubeAPIServerConfig
image: registry.k8s.io/kube-apiserver:v1.35.0
---
apiVersion: v1alpha1
kind: KubeControllerManagerConfig
image: registry.k8s.io/kube-controller-manager:v1.35.0
---
apiVersion: v1alpha1
kind: KubeSchedulerConfig
image: registry.k8s.io/kube-scheduler:v1.35.0
`,
			want: KubernetesVersions{Kubelet: "v1.35.0", APIServer: "v1.35.0", ControllerManager: "v1.35.0", Scheduler: "v1.35.0"},
		},
		{
			name: "tag pinned by digest from a registry with a port",
			cfg: `apiVersion: v1alpha1
kind: KubeletConfig
image: registry.example:5000/siderolabs/kubelet:v1.34.4@sha256:0123456789abcdef
`,
			want: KubernetesVersions{Kubelet: "v1.34.4"},
		},
		{
			name: "a worker names no control-plane images",
			cfg: `version: v1alpha1
machine:
  type: worker
  kubelet:
    image: ghcr.io/siderolabs/kubelet:v1.35.0
`,
			want: KubernetesVersions{Kubelet: "v1.35.0"},
		},
		{
			name: "no image is no version, not Talos's default",
			cfg: `version: v1alpha1
machine:
  type: controlplane
  kubelet:
    extraArgs:
      v: "2"
`,
		},
		{
			name: "a tag without a version",
			cfg: `apiVersion: v1alpha1
kind: KubeletConfig
image: ghcr.io/siderolabs/kubelet:latest
`,
		},
		{
			name: "an image key of another document kind is ignored",
			cfg: `apiVersion: v1alpha1
kind: UnattendedInstallConfig
installer:
  image: factory.talos.dev/installer:v1.14.1
image: example/other:v9.9.9
`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ReadKubernetesVersions([]byte(tt.cfg))
			require.NoError(t, err)
			assert.Equal(t, got, tt.want)
		})
	}

	_, err := ReadKubernetesVersions([]byte("secret: [valid"))
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "secret")
}

func TestReadKubernetesVersionsOfComposed(t *testing.T) {
	// A Kubernetes version is read without its pre-release suffix.
	release, _, _ := strings.Cut(strings.TrimPrefix(testKubernetesVersion, "v"), "-")
	want := "v" + release
	t.Run("control plane", func(t *testing.T) {
		composed, err := Compose(composeOpts(RoleControlPlane, "v1.14", testRealBundle(t), testPatchesResolved(t)))
		require.NoError(t, err)
		got, err := ReadKubernetesVersions(composed)
		require.NoError(t, err)
		assert.Equal(t, got, KubernetesVersions{Kubelet: want, APIServer: want, ControllerManager: want, Scheduler: want})
	})
	t.Run("worker", func(t *testing.T) {
		composed, err := Compose(composeOpts(RoleWorker, "v1.14", testRealBundle(t), testPatchesResolved(t)))
		require.NoError(t, err)
		got, err := ReadKubernetesVersions(composed)
		require.NoError(t, err)
		assert.Equal(t, got, KubernetesVersions{Kubelet: want})
	})
}
