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
	}
	return pod(name, append(base, opts...)...)
}

func podReady(status corev1.ConditionStatus) podOpt {
	return func(p *corev1.Pod) {
		p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: status}}
	}
}

func TestAPIServerReady(t *testing.T) {
	tests := []struct {
		name string
		pods []client.Object
		want bool
	}{
		{name: "no pod", want: false},
		{name: "running and ready", pods: []client.Object{apiServerPod("kube-apiserver-n1")}, want: true},
		{
			name: "running but not ready",
			pods: []client.Object{apiServerPod("kube-apiserver-n1", podReady(corev1.ConditionFalse))},
			want: false,
		},
		{
			name: "pending",
			pods: []client.Object{apiServerPod("kube-apiserver-n1", phase(corev1.PodPending))},
			want: false,
		},
		{
			name: "pod on another node",
			pods: []client.Object{apiServerPod("kube-apiserver-n2", onNode("n2"))},
			want: false,
		},
		{
			name: "wrong label",
			pods: []client.Object{apiServerPod("kube-apiserver-n1", labels(apiServerLabelKey, "kube-scheduler"))},
			want: false,
		},
		{
			name: "wrong namespace",
			pods: []client.Object{apiServerPod("kube-apiserver-n1", func(p *corev1.Pod) { p.Namespace = "ns" })},
			want: false,
		},
		{
			name: "one of several is ready",
			pods: []client.Object{
				apiServerPod("kube-apiserver-n1-old", phase(corev1.PodFailed)),
				apiServerPod("kube-apiserver-n1"),
			},
			want: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			k, _ := newTestCluster(t, nil, tt.pods...)
			got, err := k.APIServerReady(context.Background(), "n1")
			require.NoError(t, err)
			assert.Equal(t, got, tt.want)
		})
	}
}

func TestAPIServerReadyError(t *testing.T) {
	funcs := &interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return apierrors.NewInternalError(assertErr("boom"))
		},
	}
	k, _ := newTestCluster(t, funcs, apiServerPod("kube-apiserver-n1"))
	got, err := k.APIServerReady(context.Background(), "n1")
	assert.Error(t, err)
	assert.False(t, got)
}
