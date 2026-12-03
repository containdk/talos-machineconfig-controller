package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
	"github.com/containdk/talos-machineconfig-controller/internal/kubernetes"
	"github.com/containdk/talos-machineconfig-controller/internal/rollout"
	"github.com/containdk/talos-machineconfig-controller/internal/talos"
	"github.com/containdk/talos-machineconfig-controller/pkg/machineconfig"
)

var errRefused = errors.New("dial tcp 10.0.0.250:6443: connect: connection refused")

// noUpgrades is a remote cluster's reader with no tuppr upgrades in it.
type noUpgrades struct{}

func (noUpgrades) New(context.Context, []byte) (client.Reader, error) { return noUpgrades{}, nil }

func (noUpgrades) Get(_ context.Context, key client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
	return apierrors.NewNotFound(schema.GroupResource{}, key.Name)
}

func (noUpgrades) List(context.Context, client.ObjectList, ...client.ListOption) error { return nil }

// remote makes the fixture's cluster one the controller reaches through a
// kubeconfig, rather than the one it runs in.
func (f *fixture) remote() {
	f.t.Helper()
	f.create(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "kubeconfig-c1", Namespace: f.ns},
		Data:       map[string][]byte{"kubeconfig": []byte("kubeconfig")},
	})
	var tc v1alpha1.TalosCluster
	require.NoError(f.t, k8sClient.Get(f.ctx, client.ObjectKey{Namespace: f.ns, Name: clusterName}, &tc))
	tc.Spec.KubeconfigSecretRef = &v1alpha1.SecretKeyReference{Name: "kubeconfig-c1"}
	require.NoError(f.t, k8sClient.Update(f.ctx, &tc))
	f.r.Readers = noUpgrades{}
	f.r.ControllerNodeName = ""
}

func (f *fixture) resume(value string) {
	f.t.Helper()
	f.updateSet(func(s *v1alpha1.MachineConfigSet) {
		if s.Annotations == nil {
			s.Annotations = map[string]string{}
		}
		s.Annotations[v1alpha1.AnnotationResume] = value
	})
}

func TestNotAnswering(t *testing.T) {
	gr := schema.GroupResource{Resource: "nodes"}
	assert.True(t, notAnswering(errRefused))
	assert.True(t, notAnswering(context.DeadlineExceeded))
	assert.True(t, notAnswering(apierrors.NewServiceUnavailable("etcdserver: request timed out")))
	assert.True(t, notAnswering(apierrors.NewInternalError(errors.New("etcd"))))
	assert.False(t, notAnswering(apierrors.NewForbidden(gr, "", errors.New("rbac"))), "a refusal is an answer")
	assert.False(t, notAnswering(apierrors.NewNotFound(gr, "x")))
}

func TestKubernetesAPIDownObserved(t *testing.T) {
	f := newFixture(t)
	f.kube.newErr = errRefused
	f.mustReconcile()
	assert.True(t, f.decide.last().Cluster.KubernetesAPIDown, "a client that cannot be built is down too")
	f.kube.newErr = nil

	f.kube.setDown(errRefused)
	f.mustReconcile()
	assert.True(t, f.decide.last().Cluster.KubernetesAPIDown)
	assert.False(t, f.decide.last().Cluster.Remote)

	f.kube.setDown(apierrors.NewForbidden(schema.GroupResource{Resource: "nodes"}, "", errors.New("rbac")))
	f.mustReconcile()
	assert.False(t, f.decide.last().Cluster.KubernetesAPIDown)

	f.kube.setDown(nil)
	f.remote()
	f.mustReconcile()
	assert.False(t, f.decide.last().Cluster.KubernetesAPIDown)
	assert.True(t, f.decide.last().Cluster.Remote)
}

// The process decides each set as adopting until a decision settles it, and
// only a new process starts over.
func TestAdoptingUntilSettled(t *testing.T) {
	f := newFixture(t)
	calls := 0
	f.decide.answer = func(in rollout.Input) rollout.Decision {
		calls++
		return rollout.Decision{Status: in.Status, Adopted: calls > 2}
	}
	for range 4 {
		f.mustReconcile()
	}
	var adopting []bool
	for _, in := range f.decide.inputs {
		adopting = append(adopting, in.Replica.Adopting)
	}
	assert.Equal(t, []bool{true, true, true, false}, adopting)
	f.restart()
	f.r.Decide = f.decide.Decide
	f.mustReconcile()
	assert.True(t, f.decide.last().Replica.Adopting)
}

// threeControlPlanes adds two control planes to the fixture, so etcd keeps
// quorum and the API keeps answering while one node reboots.
func (f *fixture) threeControlPlanes() {
	f.addNode("cp2", machineconfig.RoleControlPlane, extraAddr, true)
	f.addNode("cp3", machineconfig.RoleControlPlane, "10.0.0.4", true)
	for _, a := range []string{cpAddr, extraAddr, "10.0.0.4"} {
		f.talos.nodes[a].etcdHealthy = true
	}
	f.talos.members = []talos.EtcdMember{{ID: 1, Hostname: "cp1"}, {ID: 2, Hostname: "cp2"}, {ID: 3, Hostname: "cp3"}}
}

// Story: on a cluster with more than one control plane, the Kubernetes API
// stops answering during a drain and answers again. The rollout is held with
// a reason naming the outage, nothing more happens until a resume, and then
// the rollout finishes.
func TestScenarioKubernetesAPIOutageHoldsTheRollout(t *testing.T) {
	f := newFixture(t)
	f.r.ControllerNodeName = "elsewhere"
	f.threeControlPlanes()
	f.needsRebootOn(1)
	f.kube.drain = kubernetes.DrainResult{Remaining: 1, BlockedBy: []string{"default/app"}}
	f.realDecide()

	f.runUntil(10, 5*time.Second, nodePhase(v1alpha1.NodeDraining, "w1"))
	f.kube.setDown(errRefused)
	for range 4 {
		f.advance(10 * time.Second)
		f.mustReconcile()
	}
	set := f.get(setName)
	require.True(t, stalledWith(rollout.ReasonKubernetesAPIOutage)(set))
	require.NotNil(t, set.Status.Rollout.Hold)
	assert.Contains(t, set.Status.Rollout.Hold.Message, "node w1 was Draining")

	f.kube.setDown(nil)
	f.kube.mu.Lock()
	f.kube.drain = kubernetes.DrainResult{Done: true}
	f.kube.mu.Unlock()
	kcalls, tcalls := f.kube.callLog(), f.talos.callLog()
	for range 5 {
		f.advance(time.Minute)
		f.mustReconcile()
	}
	set = f.get(setName)
	assert.Equal(t, v1alpha1.RolloutPaused, rolloutPhase(t, set), "stays held when the API is back")
	assert.Equal(t, kcalls, f.kube.callLog(), "nothing is drained or uncordoned while held")
	assert.Equal(t, tcalls, f.talos.callLog(), "nothing is written to Talos while held")
	assert.True(t, hasEvent(f.events(), "Warning "+rollout.ReasonKubernetesAPIOutage))

	f.resume("1")
	set = f.runUntil(60, 20*time.Second, completed)
	assert.Equal(t, v1alpha1.RolloutCompleted, rolloutPhase(t, set))
	assert.Equal(t, 1, count(f.talos.callLog(), "Reboot "+workerAddr))
	assert.Equal(t, 1, count(f.kube.callLog(), "Cordon w1"))
}

// soleControlPlaneReboot sets up a remote cluster whose only control plane
// needs a reboot; while it reboots its Talos and Kubernetes APIs are down.
func (f *fixture) soleControlPlaneReboot() {
	f.remote()
	f.needsRebootOn(0)
	f.realDecide()
	f.talos.onReboot = func(n *fakeTalosNode) {
		n.unreachable = true
		f.kube.setDown(errRefused)
	}
}

func (f *fixture) soleControlPlaneBack() {
	f.kube.setDown(nil)
	f.talos.reachable(cpAddr, true)
}

// Story: the only control plane of a remote cluster reboots; the Kubernetes
// API is down while it does, within the node's timeout, and the node comes
// back at its target, so the rollout continues.
func TestScenarioSoleControlPlaneRebootOutageIsExpected(t *testing.T) {
	f := newFixture(t)
	f.soleControlPlaneReboot()

	f.runUntil(20, 5*time.Second, nodePhase(v1alpha1.NodeRebooting, "cp1"))
	for range 6 {
		f.advance(time.Minute)
		f.mustReconcile()
	}
	set := f.get(setName)
	assert.Equal(t, v1alpha1.NodeRebooting, nodeStatus(set, "cp1").Phase)
	assert.Nil(t, set.Status.Rollout.Hold)

	f.soleControlPlaneBack()
	set = f.runUntil(60, 20*time.Second, completed)
	assert.Equal(t, v1alpha1.RolloutCompleted, rolloutPhase(t, set))
	assert.Equal(t, 1, count(f.talos.callLog(), "Reboot "+cpAddr))
	assert.Equal(t, "resolved:cfg-cp1-reboot", string(f.talos.node(cpAddr).active))
	assert.False(t, f.kube.isCordoned("cp1"))
}

// Story: the controller restarts while the only control plane of a remote
// cluster reboots. The new process waits for the node and continues
// unattended once it is back at its target.
func TestScenarioRestartDuringSoleControlPlaneReboot(t *testing.T) {
	f := newFixture(t)
	f.soleControlPlaneReboot()

	f.runUntil(20, 5*time.Second, nodePhase(v1alpha1.NodeRebooting, "cp1"))
	f.restart()
	for range 3 {
		f.advance(time.Minute)
		f.mustReconcile()
	}
	set := f.get(setName)
	assert.Nil(t, set.Status.Rollout.Hold)
	assert.Contains(t, set.Status.Rollout.Message, "waiting for it to come back at its target")

	f.soleControlPlaneBack()
	set = f.runUntil(60, 20*time.Second, completed)
	assert.Equal(t, v1alpha1.RolloutCompleted, rolloutPhase(t, set))
	assert.Equal(t, 1, count(f.talos.callLog(), "Reboot "+cpAddr))
	assert.True(t, hasEvent(f.events(), "Normal "+rollout.ReasonTakeoverVerified))
}

// Story: the controller restarts during an outage of the API it records the
// rollout in, while a worker of a cluster with three control planes reboots,
// so no pause could be recorded. The new process holds the rollout and
// touches no node, also after the node and the API are back, until a resume.
func TestScenarioRestartDuringOutageHolds(t *testing.T) {
	f := newFixture(t)
	f.r.ControllerNodeName = "elsewhere"
	f.threeControlPlanes()
	f.needsRebootOn(1)
	f.realDecide()
	f.talos.onReboot = func(n *fakeTalosNode) { n.unreachable = true }

	f.runUntil(20, 5*time.Second, nodePhase(v1alpha1.NodeRebooting, "w1"))
	f.kube.setDown(errRefused)
	f.restart()
	f.advance(time.Minute)
	f.mustReconcile()
	f.kube.setDown(nil)
	f.talos.reachable(workerAddr, true)
	kcalls, tcalls := f.kube.callLog(), f.talos.callLog()
	for range 5 {
		f.advance(time.Minute)
		f.mustReconcile()
	}
	set := f.get(setName)
	require.True(t, stalledWith(rollout.ReasonTakeoverUnverified)(set))
	assert.Equal(t, kcalls, f.kube.callLog())
	assert.Equal(t, tcalls, f.talos.callLog())

	f.resume("1")
	set = f.runUntil(60, 20*time.Second, completed)
	assert.Equal(t, v1alpha1.RolloutCompleted, rolloutPhase(t, set))
	assert.Equal(t, 1, count(f.talos.callLog(), "Reboot "+workerAddr))
}
