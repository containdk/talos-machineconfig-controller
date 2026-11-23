package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	fluxmeta "github.com/fluxcd/pkg/apis/meta"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	"github.com/neticdk/go-stdlib/assert"
	"github.com/neticdk/go-stdlib/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
	"github.com/containdk/talos-machineconfig-controller/pkg/machineconfig"
)

func createGitRepository(t *testing.T, ns, name, revision string) {
	t.Helper()
	ctx := context.Background()
	repo := &sourcev1.GitRepository{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec:       sourcev1.GitRepositorySpec{URL: "https://example.invalid/repo.git", Interval: metav1.Duration{Duration: time.Minute}},
	}
	require.NoError(t, k8sClient.Create(ctx, repo))
	repo.Status.Artifact = &fluxmeta.Artifact{Path: "p", URL: "http://example.invalid/a.tar.gz", Revision: revision, LastUpdateTime: metav1.Now()}
	require.NoError(t, k8sClient.Status().Update(ctx, repo))
}

func clusterReady(t *testing.T, ns string) *metav1.Condition {
	t.Helper()
	var tc v1alpha1.TalosCluster
	require.NoError(t, k8sClient.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: clusterName}, &tc))
	return meta.FindStatusCondition(tc.Status.Conditions, v1alpha1.ConditionReady)
}

func TestTalosClusterReconciler(t *testing.T) {
	f := newFixture(t)
	kube := newFakeKube()
	r := &TalosClusterReconciler{Client: k8sClient, Talos: f.talos, Kubernetes: kube}
	req := ctrl.Request{NamespacedName: client.ObjectKey{Namespace: f.ns, Name: clusterName}}

	_, err := r.Reconcile(f.ctx, req)
	require.NoError(t, err)
	c := clusterReady(t, f.ns)
	require.NotNil(t, c)
	assert.Equal(t, c.Status, metav1.ConditionTrue)
	assert.Equal(t, c.Reason, ReasonValid)
	assert.Equal(t, f.talos.closed, 1, "the validation client is closed")

	// A kubeconfig reference to a missing Secret.
	var tc v1alpha1.TalosCluster
	require.NoError(t, k8sClient.Get(f.ctx, req.NamespacedName, &tc))
	tc.Spec.KubeconfigSecretRef = &v1alpha1.SecretKeyReference{Name: "kubeconfig-c1"}
	require.NoError(t, k8sClient.Update(f.ctx, &tc))
	_, err = r.Reconcile(f.ctx, req)
	require.NoError(t, err)
	c = clusterReady(t, f.ns)
	assert.Equal(t, c.Status, metav1.ConditionFalse)
	assert.Equal(t, c.Reason, reasonSecretNotFound)

	// Present but unparseable.
	f.create(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "kubeconfig-c1", Namespace: f.ns},
		Data:       map[string][]byte{"kubeconfig": []byte("not a kubeconfig")},
	})
	kube.newErr = errors.New("invalid kubeconfig")
	_, err = r.Reconcile(f.ctx, req)
	require.NoError(t, err)
	c = clusterReady(t, f.ns)
	assert.Equal(t, c.Status, metav1.ConditionFalse)
	assert.Equal(t, c.Reason, ReasonKubeconfigInvalid)

	// A key that is missing from the Secret.
	require.NoError(t, k8sClient.Get(f.ctx, req.NamespacedName, &tc))
	tc.Spec.KubeconfigSecretRef.Key = "other"
	require.NoError(t, k8sClient.Update(f.ctx, &tc))
	_, err = r.Reconcile(f.ctx, req)
	require.NoError(t, err)
	assert.Equal(t, clusterReady(t, f.ns).Reason, reasonSecretInvalid)
}

// TestManagerWatches runs both reconcilers in a manager and checks that the
// watches and indexes enqueue a set when its Secret changes.
func TestManagerWatches(t *testing.T) {
	f := newFixture(t)
	mgr, err := ctrl.NewManager(testCfg, ctrl.Options{
		Scheme:     testScheme,
		Metrics:    metricsserver.Options{BindAddress: "0"},
		Controller: config.Controller{SkipNameValidation: ptr.To(true)},
	})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, SetupIndexes(ctx, mgr))

	f.r.Client = mgr.GetClient()
	f.r.APIReader = mgr.GetAPIReader()
	f.r.Recorder = events.NewFakeRecorder(1000)
	require.NoError(t, f.r.SetupWithManager(mgr))
	require.NoError(t, (&TalosClusterReconciler{Client: mgr.GetClient(), Talos: f.talos, Kubernetes: f.kube}).SetupWithManager(mgr))

	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()

	eventually(t, func() bool {
		set := f.get(setName)
		return set.Status.ObservedGeneration == set.Generation && f.decide.calls() > 0
	})
	eventually(t, func() bool {
		c := clusterReady(t, f.ns)
		return c != nil && c.Status == metav1.ConditionTrue
	})

	before := f.decide.calls()
	var s corev1.Secret
	require.NoError(t, k8sClient.Get(f.ctx, client.ObjectKey{Namespace: f.ns, Name: "secrets-c1"}, &s))
	s.Data[machineconfig.SecretKeyBootstrapSecrets] = []byte("rotated")
	require.NoError(t, k8sClient.Update(f.ctx, &s))
	eventually(t, func() bool { return f.decide.calls() > before })

	before = f.decide.calls()
	createGitRepository(t, f.ns, "repo", "rev9")
	eventually(t, func() bool { return f.decide.calls() > before })

	cancel()
	require.NoError(t, <-done)
}

func eventually(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("condition not met in time")
}
