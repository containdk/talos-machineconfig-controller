package controller

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
)

// withoutKubernetes declares the fixture's cluster standalone, and makes any
// Kubernetes call fail the way a cluster without an API does.
func (f *fixture) withoutKubernetes() {
	f.t.Helper()
	var tc v1alpha1.TalosCluster
	require.NoError(f.t, k8sClient.Get(f.ctx, client.ObjectKey{Namespace: f.ns, Name: clusterName}, &tc))
	tc.Spec.Kubernetes = v1alpha1.KubernetesNone
	require.NoError(f.t, k8sClient.Update(f.ctx, &tc))
	f.kube.setDown(assert.AnError)
}

func TestStandaloneObservation(t *testing.T) {
	f := newFixture(t)
	f.withoutKubernetes()
	f.talos.nodes[workerAddr].unhealthyContainers = []string{"web"}

	f.mustReconcile()
	in := f.decide.last()

	assert.Empty(t, f.kube.callLog(), "no Kubernetes API is called")
	assert.True(t, in.Cluster.NoKubernetes)
	assert.False(t, in.Cluster.KubernetesAPIDown)
	assert.True(t, in.Cluster.ChecksPassing)
	assert.Empty(t, in.Cluster.Holds)
	assert.Empty(t, in.Cluster.ControllerNode)
	assert.Equal(t, []string{"w1"}, in.Cluster.Unavailable)
	assert.False(t, in.Nodes["cp1"].EtcdMember)
	assert.True(t, in.Nodes["cp1"].TalosHealthy)
	assert.True(t, in.Nodes["cp1"].KubernetesAbsent)
	assert.False(t, in.Nodes["w1"].TalosHealthy)
	assert.Equal(t, []string{"web"}, in.Nodes["w1"].UnhealthyContainers)
}

func TestStandaloneCELChecksNeverPass(t *testing.T) {
	f := newFixture(t)
	f.withoutKubernetes()
	f.updateSet(func(s *v1alpha1.MachineConfigSet) {
		s.Spec.Rollout.HealthChecks.Checks = []v1alpha1.HealthCheck{{APIVersion: "apps/v1", Kind: "Deployment", Name: "x", Namespace: "y", Expr: "true"}}
	})
	f.mustReconcile()
	in := f.decide.last()
	assert.False(t, in.Cluster.ChecksPassing)
	assert.Contains(t, in.Cluster.ChecksMessage, "kubernetes None")
}

func TestStandaloneHoldsOnAKubernetesNode(t *testing.T) {
	f := newFixture(t)
	f.withoutKubernetes()
	f.realDecide()
	f.talos.nodes[cpAddr].kubernetes = true
	f.nodes[1].Tokenized = append(bytes.Clone(f.nodes[1].Tokenized), []byte("-new")...)
	f.fetcher.set("rev1", f.nodes)
	for range 3 {
		f.mustReconcile()
	}
	w := nodeStatus(f.get(setName), "w1")
	require.NotNil(t, w)
	assert.Contains(t, w.Message, "node cp1 runs the kubelet or etcd")
	assert.Equal(t, v1alpha1.NodePreflight, w.Phase)
}

func TestTalosClusterRefusesKubeconfigWithoutKubernetes(t *testing.T) {
	f := newFixture(t)
	var tc v1alpha1.TalosCluster
	require.NoError(t, k8sClient.Get(f.ctx, client.ObjectKey{Namespace: f.ns, Name: clusterName}, &tc))
	assert.Equal(t, v1alpha1.KubernetesEnabled, tc.Spec.Kubernetes, "the default")
	tc.Spec.Kubernetes = v1alpha1.KubernetesNone
	tc.Spec.KubeconfigSecretRef = &v1alpha1.SecretKeyReference{Name: "k"}
	err := k8sClient.Update(f.ctx, &tc)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "kubeconfigSecretRef cannot be set when kubernetes is None")
}
