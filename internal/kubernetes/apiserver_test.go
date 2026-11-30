package kubernetes

import (
	"context"
	"testing"

	"github.com/neticdk/go-stdlib/assert"
	"github.com/neticdk/go-stdlib/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// apiServerPod is a kube-apiserver mirror pod as Talos's kubelet reports it.
func apiServerPod(name string, opts ...podOpt) *corev1.Pod {
	base := []podOpt{
		func(p *corev1.Pod) { p.Namespace = metav1.NamespaceSystem },
		labels(apiServerLabelKey, apiServerLabelValue),
		mirror,
		podReady(corev1.ConditionTrue),
		image("kube-apiserver", "registry.k8s.io/kube-apiserver:v1.35.1"),
	}
	return pod(name, append(base, opts...)...)
}

func podReady(status corev1.ConditionStatus) podOpt {
	return func(p *corev1.Pod) {
		p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: status}}
	}
}

func image(container, img string) podOpt {
	return func(p *corev1.Pod) {
		p.Spec.Containers = []corev1.Container{{Name: container, Image: img}}
	}
}

func TestAPIServer(t *testing.T) {
	tests := []struct {
		name string
		pods []client.Object
		want APIServerState
	}{
		{name: "no pod", want: APIServerState{}},
		{
			name: "running and ready",
			pods: []client.Object{apiServerPod("kube-apiserver-n1")},
			want: APIServerState{Ready: true, Version: "v1.35.1"},
		},
		{
			name: "running but not ready still reports its version",
			pods: []client.Object{apiServerPod("kube-apiserver-n1", podReady(corev1.ConditionFalse))},
			want: APIServerState{Version: "v1.35.1"},
		},
		{
			name: "pending",
			pods: []client.Object{apiServerPod("kube-apiserver-n1", phase(corev1.PodPending))},
			want: APIServerState{Version: "v1.35.1"},
		},
		{
			name: "pod on another node",
			pods: []client.Object{apiServerPod("kube-apiserver-n2", onNode("n2"))},
		},
		{
			name: "wrong label",
			pods: []client.Object{apiServerPod("kube-apiserver-n1", labels(apiServerLabelKey, "kube-scheduler"))},
		},
		{
			name: "wrong namespace",
			pods: []client.Object{apiServerPod("kube-apiserver-n1", func(p *corev1.Pod) { p.Namespace = "ns" })},
		},
		{
			name: "the ready one of several gives the version",
			pods: []client.Object{
				apiServerPod("kube-apiserver-n1-old", phase(corev1.PodFailed), image("kube-apiserver", "registry.k8s.io/kube-apiserver:v1.34.2")),
				apiServerPod("kube-apiserver-n1"),
			},
			want: APIServerState{Ready: true, Version: "v1.35.1"},
		},
		{
			name: "build suffix and digest are dropped",
			pods: []client.Object{apiServerPod("kube-apiserver-n1",
				image("kube-apiserver", "mirror.example:5000/kube-apiserver:v1.35.1-rc.0@sha256:0123"))},
			want: APIServerState{Ready: true, Version: "v1.35.1"},
		},
		{
			name: "a tag without a version",
			pods: []client.Object{apiServerPod("kube-apiserver-n1", image("kube-apiserver", "registry.k8s.io/kube-apiserver:latest"))},
			want: APIServerState{Ready: true},
		},
		{
			name: "only the kube-apiserver container counts",
			pods: []client.Object{apiServerPod("kube-apiserver-n1", image("sidecar", "example/sidecar:v9.9.9"))},
			want: APIServerState{Ready: true},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			k, _ := newTestCluster(t, nil, tt.pods...)
			got, err := k.APIServer(context.Background(), "n1")
			require.NoError(t, err)
			assert.Equal(t, got, tt.want)
		})
	}
}

func TestAPIServerError(t *testing.T) {
	funcs := &interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return apierrors.NewInternalError(assertErr("boom"))
		},
	}
	k, _ := newTestCluster(t, funcs, apiServerPod("kube-apiserver-n1"))
	got, err := k.APIServer(context.Background(), "n1")
	assert.Error(t, err)
	assert.Equal(t, got, APIServerState{})
}
