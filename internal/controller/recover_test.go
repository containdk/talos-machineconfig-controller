package controller

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
	"github.com/containdk/talos-machineconfig-controller/pkg/machineconfig"
)

// recoverySpy stands in for machineconfig.SecretsFromConfig and records what
// the reconciler resolved with.
type recoverySpy struct {
	mu       sync.Mutex
	from     []string
	resolved []string
}

func (s *recoverySpy) recover(cfg []byte) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.from = append(s.from, string(cfg))
	return []byte("recovered"), nil
}

func (s *recoverySpy) resolve(tokenized []byte, sec machineconfig.Secrets) ([]byte, error) {
	s.mu.Lock()
	s.resolved = append(s.resolved, string(sec.TalosSecrets))
	s.mu.Unlock()
	return fakeResolve(tokenized, sec)
}

func (s *recoverySpy) recoveries() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.from...)
}

// withoutTalosSecrets leaves only bootstrap-secrets.yaml in the cluster Secret.
func withoutTalosSecrets(f *fixture) *recoverySpy {
	f.t.Helper()
	var s corev1.Secret
	require.NoError(f.t, k8sClient.Get(f.ctx, client.ObjectKey{Namespace: f.ns, Name: "secrets-c1"}, &s))
	delete(s.Data, machineconfig.SecretKeyTalosSecrets)
	require.NoError(f.t, k8sClient.Update(f.ctx, &s))
	spy := &recoverySpy{}
	f.r.RecoverSecrets = spy.recover
	f.r.Resolve = spy.resolve
	return spy
}

func TestTalosSecretsRecoveredFromAControlPlane(t *testing.T) {
	f := newFixture(t)
	spy := withoutTalosSecrets(f)

	f.mustReconcile()
	f.mustReconcile()

	assert.Equal(t, []string{"resolved:cfg-cp1"}, spy.recoveries(), "recovered once, from the control plane, then cached")
	assert.NotEmpty(t, spy.resolved)
	for _, ts := range spy.resolved {
		assert.Equal(t, "recovered", ts)
	}
	assert.Equal(t, 2, f.decide.calls())
	c := condition(f.get(setName), v1alpha1.ConditionSourceReady)
	require.NotNil(t, c)
	assert.Equal(t, metav1.ConditionTrue, c.Status)
}

func TestTalosSecretsInTheSecretAreNotRecovered(t *testing.T) {
	f := newFixture(t)
	spy := &recoverySpy{}
	f.r.RecoverSecrets = spy.recover

	f.mustReconcile()

	assert.Empty(t, spy.recoveries())
}

func TestTalosSecretsRecoveredAgainForANewCredential(t *testing.T) {
	f := newFixture(t)
	spy := withoutTalosSecrets(f)
	f.mustReconcile()

	var s corev1.Secret
	require.NoError(t, k8sClient.Get(f.ctx, client.ObjectKey{Namespace: f.ns, Name: "talosconfig-c1"}, &s))
	s.Data["talosconfig"] = []byte("renewed")
	require.NoError(t, k8sClient.Update(f.ctx, &s))
	f.mustReconcile()

	assert.Len(t, spy.recoveries(), 2)
}

func TestTalosSecretsUnavailableWhenNoControlPlaneAnswers(t *testing.T) {
	f := newFixture(t)
	spy := withoutTalosSecrets(f)
	f.talos.nodes[cpAddr].unreachable = true

	_, err := f.reconcile()
	require.Error(t, err, "retried with backoff")

	assert.Empty(t, spy.recoveries())
	assert.Equal(t, 0, f.decide.calls(), "nothing is decided, so nothing is applied")
	c := condition(f.get(setName), v1alpha1.ConditionSourceReady)
	require.NotNil(t, c)
	assert.Equal(t, metav1.ConditionFalse, c.Status)
	assert.Equal(t, ReasonTalosSecretsUnavailable, c.Reason)
	assert.Contains(t, c.Message, "no control plane")
}

func TestTalosSecretsUnavailableWithoutAControlPlane(t *testing.T) {
	f := newFixture(t)
	withoutTalosSecrets(f)
	f.fetcher.set("rev2", f.nodes[1:])

	res := f.mustReconcile()

	assert.Equal(t, waitInterval, res.RequeueAfter)
	c := condition(f.get(setName), v1alpha1.ConditionSourceReady)
	require.NotNil(t, c)
	assert.Equal(t, ReasonTalosSecretsUnavailable, c.Reason)
	assert.Contains(t, c.Message, "names no control plane")
	assert.Nil(t, condition(f.get(setName), v1alpha1.ConditionStalled))
}
