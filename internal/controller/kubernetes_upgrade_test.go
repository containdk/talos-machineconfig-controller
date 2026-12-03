package controller

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
	"github.com/containdk/talos-machineconfig-controller/internal/kubernetes"
	"github.com/containdk/talos-machineconfig-controller/internal/rollout"
	"github.com/containdk/talos-machineconfig-controller/pkg/machineconfig"
)

// componentWords are the words the fake configurations name each
// component's version with, such as "apiserver=v1.36.0".
var componentWords = map[string]string{
	rollout.ComponentAPIServer:         "apiserver=",
	rollout.ComponentControllerManager: "controllermanager=",
	rollout.ComponentScheduler:         "scheduler=",
	rollout.ComponentKubelet:           "kubelet=",
}

// wordVersions reads every component word.
func wordVersions(cfg []byte) (machineconfig.KubernetesVersions, error) {
	var kv machineconfig.KubernetesVersions
	for _, w := range bytes.Fields(cfg) {
		s := string(w)
		for prefix, f := range map[string]*string{
			"apiserver=": &kv.APIServer, "controllermanager=": &kv.ControllerManager,
			"scheduler=": &kv.Scheduler, "kubelet=": &kv.Kubelet,
		} {
			if v, ok := strings.CutPrefix(s, prefix); ok {
				*f = v
			}
		}
	}
	return kv, nil
}

// wordIntermediate replaces the active configuration's word for each
// component with the desired one's.
func wordIntermediate(active, desired []byte, components []string) ([]byte, error) {
	want := map[string]string{}
	for _, w := range bytes.Fields(desired) {
		for _, c := range components {
			if strings.HasPrefix(string(w), componentWords[c]) {
				want[componentWords[c]] = string(w)
			}
		}
	}
	words := strings.Fields(string(active))
	for i, w := range words {
		for prefix, d := range want {
			if strings.HasPrefix(w, prefix) {
				words[i] = d
			}
		}
	}
	return []byte(strings.Join(words, " ")), nil
}

func k8sConfig(name, version string, controlPlane bool) string {
	cfg := "cfg-" + name + " kubelet=" + version
	if controlPlane {
		cfg += " apiserver=" + version + " controllermanager=" + version + " scheduler=" + version
	}
	return cfg
}

// kubernetesFixture runs the real Decide on a control plane and a worker on
// Kubernetes v1.35.0, whose configurations name v1.36.0.
func kubernetesFixture(t *testing.T) *fixture {
	f := newFixture(t)
	f.r.Decide = rollout.Decide
	f.r.KubernetesVersions = wordVersions
	f.r.Intermediate = wordIntermediate
	f.talos.nodes[cpAddr].set([]byte("resolved:" + k8sConfig("cp1", "v1.35.0", true)))
	f.talos.nodes[workerAddr].set([]byte("resolved:" + k8sConfig("w1", "v1.35.0", false)))
	f.nodes[0].Tokenized = []byte(k8sConfig("cp1", "v1.36.0", true))
	f.nodes[1].Tokenized = []byte(k8sConfig("w1", "v1.36.0", false))
	f.fetcher.set("rev1", f.nodes)
	f.updateSet(func(s *v1alpha1.MachineConfigSet) {
		s.Spec.Mode = v1alpha1.ModeReconcile
		s.Spec.Rollout.KubernetesUpgrade = v1alpha1.KubernetesUpgradeController
	})
	return f
}

// syncKube makes Kubernetes report the versions each node's active
// configuration names, as the restarted components would.
func (f *fixture) syncKube() {
	for name, addr := range map[string]string{"cp1": cpAddr, "w1": workerAddr} {
		kv, _ := wordVersions(f.talos.node(addr).active)
		f.kube.mu.Lock()
		f.kube.nodes[name] = kubernetes.NodeState{Exists: true, Ready: true, KubeletVersion: kv.Kubelet}
		if name == "cp1" {
			f.kube.apiServerVersion = kv.APIServer
		}
		f.kube.mu.Unlock()
	}
}

func (f *fixture) runKube(rounds int, done func(*v1alpha1.MachineConfigSet) bool) *v1alpha1.MachineConfigSet {
	f.t.Helper()
	var set *v1alpha1.MachineConfigSet
	for range rounds {
		f.syncKube()
		f.mustReconcile()
		set = f.get(setName)
		if done(set) {
			return set
		}
		f.advance(20 * time.Second)
	}
	return set
}

func awaitingApproval(set *v1alpha1.MachineConfigSet) bool {
	return set.Status.Rollout != nil && set.Status.Rollout.Phase == v1alpha1.RolloutAwaitingApproval
}

func TestRealDecideKubernetesUpgrade(t *testing.T) {
	f := kubernetesFixture(t)

	set := f.runKube(10, awaitingApproval)
	require.True(t, awaitingApproval(set), "rollout: %+v", set.Status.Rollout)
	assert.Equal(t, v1alpha1.KubernetesStepAPIServer, set.Status.Rollout.KubernetesStep)
	c := condition(set, v1alpha1.ConditionApprovalRequired)
	require.NotNil(t, c)
	assert.Equal(t, metav1.ConditionTrue, c.Status)
	assert.Contains(t, c.Message, f.desiredDigest())
	assert.Equal(t, []string{"DryRun 10.0.0.1"}, f.talos.callLog(), "only the dry run of the first step runs before the approval")

	f.updateSet(func(s *v1alpha1.MachineConfigSet) {
		s.Spec.Rollout.ApprovedReboot = &v1alpha1.RebootApproval{Digest: set.Status.Rollout.Digest}
	})
	set = f.runKube(200, completed)
	require.True(t, completed(set), "rollout: %+v", set.Status.Rollout)

	var tries []string
	for _, call := range f.talos.callLog() {
		if strings.HasPrefix(call, "ApplyTry") {
			tries = append(tries, call)
		}
	}
	assert.Equal(t, []string{"ApplyTry 10.0.0.1", "ApplyTry 10.0.0.1", "ApplyTry 10.0.0.1", "ApplyTry 10.0.0.2"}, tries,
		"the control plane takes three steps, the worker one")
	for _, call := range f.talos.callLog() {
		assert.False(t, strings.HasPrefix(call, "Reboot"), "a Kubernetes upgrade reboots nothing")
		assert.False(t, strings.HasSuffix(call, "Staged"))
	}
	assert.Equal(t, "resolved:"+k8sConfig("cp1", "v1.36.0", true), string(f.talos.node(cpAddr).persisted))
	assert.Equal(t, "resolved:"+k8sConfig("w1", "v1.36.0", false), string(f.talos.node(workerAddr).persisted))
	assert.Equal(t, f.desiredDigest(), set.Status.LastAppliedDigest)
}

func TestKubernetesStepSendsTheIntermediateConfiguration(t *testing.T) {
	f := kubernetesFixture(t)
	set := f.runKube(10, awaitingApproval)
	require.True(t, awaitingApproval(set))
	f.updateSet(func(s *v1alpha1.MachineConfigSet) {
		s.Spec.Rollout.ApprovedReboot = &v1alpha1.RebootApproval{Digest: set.Status.Rollout.Digest}
	})
	f.runKube(20, func(*v1alpha1.MachineConfigSet) bool {
		return bytes.Contains(f.talos.node(cpAddr).active, []byte("apiserver=v1.36.0"))
	})
	assert.Equal(t, "resolved:cfg-cp1 kubelet=v1.35.0 apiserver=v1.36.0 controllermanager=v1.35.0 scheduler=v1.35.0",
		string(f.talos.node(cpAddr).active), "the API server step moves the API server only")
}

func TestKubernetesStepRefusesAConfigurationItDidNotObserve(t *testing.T) {
	a := &actionRun{
		set: &v1alpha1.MachineConfigSet{Status: v1alpha1.MachineConfigSetStatus{Rollout: &v1alpha1.RolloutStatus{
			Phase: v1alpha1.RolloutProgressing, KubernetesStep: v1alpha1.KubernetesStepKubelet,
		}}},
		ds:  &desiredState{Resolved: map[string][]byte{"cp1": []byte("desired")}},
		obs: &observation{Step: v1alpha1.KubernetesStepAPIServer, Targets: map[string][]byte{"cp1": []byte("intermediate")}, Addresses: map[string]string{"cp1": cpAddr}},
	}
	_, _, err := a.target("cp1")
	require.Error(t, err, "the step moved since the node was observed")

	a.obs.Step = v1alpha1.KubernetesStepKubelet
	a.obs.Targets = map[string][]byte{}
	_, _, err = a.target("cp1")
	require.Error(t, err, "no intermediate configuration is no configuration, never the desired one")

	a.obs.Targets["cp1"] = []byte("intermediate")
	cfg, _, err := a.target("cp1")
	require.NoError(t, err)
	assert.Equal(t, "intermediate", string(cfg))
}
