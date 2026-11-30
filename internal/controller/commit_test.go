package controller

import (
	"errors"
	"testing"
	"time"

	"github.com/neticdk/go-stdlib/assert"
	"github.com/neticdk/go-stdlib/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
	"github.com/containdk/talos-machineconfig-controller/internal/kubernetes"
	"github.com/containdk/talos-machineconfig-controller/internal/rollout"
)

// triedWorker puts w1 mid-try: the active slot runs the desired bytes, the
// persisted one still holds the old configuration.
func triedWorker(f *fixture) {
	f.talos.nodes[workerAddr].persisted = []byte("old")
}

func TestCommitPreconditions(t *testing.T) {
	tests := []struct {
		name    string
		prepare func(f *fixture)
		action  func(f *fixture) rollout.Action
		wantErr string
	}{
		{
			name: "boot ID changed",
			action: func(*fixture) rollout.Action {
				return rollout.Action{Type: rollout.ActionCommit, Node: "w1", ExpectBootID: "boot-w1-before"}
			},
			wantErr: "node rebooted",
		},
		{
			name:    "node is not running the tried configuration",
			prepare: func(f *fixture) { f.talos.revert(workerAddr) },
			action: func(*fixture) rollout.Action {
				return rollout.Action{Type: rollout.ActionCommit, Node: "w1", ExpectBootID: "boot-w1"}
			},
			wantErr: "node is not running the tried configuration",
		},
		{
			name: "deadline passed",
			action: func(f *fixture) rollout.Action {
				return rollout.Action{Type: rollout.ActionCommit, Node: "w1", ExpectBootID: "boot-w1", Deadline: f.clock().Add(-time.Second)}
			},
			wantErr: "commit deadline",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			triedWorker(f)
			if tt.prepare != nil {
				tt.prepare(f)
			}
			f.decide.answer = withLastAction(rollout.ActionCommit, tt.action(f))

			res := f.mustReconcile()
			assert.Equal(t, res.RequeueAfter, actionRetryInterval)
			assert.NotContains(t, f.talos.callLog(), "Apply 10.0.0.2 NoReboot", "nothing is sent to Talos")
			assert.Equal(t, string(f.talos.node(workerAddr).persisted), "old")

			la := nodeStatus(f.get(setName), "w1").LastAction
			require.NotNil(t, la)
			assert.False(t, la.Acknowledged)
			assert.False(t, la.Rejected, "a refused commit is not the node rejecting the bytes")
			assert.Contains(t, la.Error, tt.wantErr)
			assert.True(t, hasEvent(f.events(), "Warning ActionFailed Commit on w1 failed: "+tt.wantErr))
		})
	}
}

func TestCommitCarriesTheDeadline(t *testing.T) {
	f := newFixture(t)
	triedWorker(f)
	f.decide.answer = withLastAction(rollout.ActionCommit, rollout.Action{
		Type: rollout.ActionCommit, Node: "w1", ExpectBootID: "boot-w1", Deadline: f.clock().Add(2 * time.Minute),
	})

	f.mustReconcile()
	assert.Equal(t, f.talos.callLog(), []string{"Apply 10.0.0.2 NoReboot"})
	w := f.talos.node(workerAddr)
	assert.Equal(t, string(w.active), "resolved:cfg-w1")
	assert.Equal(t, string(w.persisted), "resolved:cfg-w1")
	assert.True(t, nodeStatus(f.get(setName), "w1").LastAction.Acknowledged)

	// The deadline is relative to the reconciler's clock, so the context
	// closes two minutes from now on the wall clock.
	d := f.talos.lastApplyDeadline()
	require.NotNil(t, d, "the commit runs under the deadline")
	left := time.Until(*d)
	assert.True(t, left > time.Minute && left <= 2*time.Minute, "deadline in %s", left)
}

func TestCommitWithoutDeadline(t *testing.T) {
	f := newFixture(t)
	triedWorker(f)
	f.decide.answer = withLastAction(rollout.ActionCommit, rollout.Action{Type: rollout.ActionCommit, Node: "w1"})

	f.mustReconcile()
	assert.Equal(t, f.talos.callLog(), []string{"Apply 10.0.0.2 NoReboot"})
	assert.Nil(t, f.talos.lastApplyDeadline())
	assert.Equal(t, string(f.talos.node(workerAddr).persisted), "resolved:cfg-w1")
}

// rebooting answers like progressing with cp1 in Rebooting and the given reboot as its LastAction.
func rebooting(action rollout.Action) func(rollout.Input) rollout.Decision {
	return func(in rollout.Input) rollout.Decision {
		d := progressing(action)(in)
		d.Status.Rollout.CurrentNode = "cp1"
		d.Status.Nodes[0].Phase = v1alpha1.NodeRebooting
		d.Status.Nodes[0].LastAction = &v1alpha1.NodeAction{Type: string(rollout.ActionReboot), Attempt: 1, IssuedAt: metav1.NewTime(in.Now)}
		return d
	}
}

func TestRebootForfeitsEtcdLeadership(t *testing.T) {
	t.Run("forfeit precedes the reboot", func(t *testing.T) {
		f := newFixture(t)
		f.decide.answer = rebooting(rollout.Action{Type: rollout.ActionReboot, Node: "cp1", ForfeitEtcd: true})

		f.mustReconcile()
		assert.Equal(t, f.talos.callLog(), []string{"EtcdForfeitLeadership 10.0.0.1", "Reboot 10.0.0.1"})
		cp := f.talos.node(cpAddr)
		assert.Equal(t, cp.forfeits, 1)
		assert.Equal(t, cp.bootID, "boot-cp1-rebooted")
		assert.True(t, nodeStatus(f.get(setName), "cp1").LastAction.Acknowledged)
		assert.True(t, hasEvent(f.events(), "Normal EtcdLeadershipForfeited forfeited etcd leadership on cp1"))
	})

	t.Run("a failed forfeit stops the reboot", func(t *testing.T) {
		f := newFixture(t)
		f.talos.failOp(opForfeit, errors.New("no leader"))
		f.decide.answer = rebooting(rollout.Action{Type: rollout.ActionReboot, Node: "cp1", ForfeitEtcd: true})

		res := f.mustReconcile()
		assert.Equal(t, res.RequeueAfter, actionRetryInterval)
		assert.Equal(t, f.talos.callLog(), []string{"EtcdForfeitLeadership 10.0.0.1"})
		cp := f.talos.node(cpAddr)
		assert.Equal(t, cp.forfeits, 0)
		assert.Equal(t, cp.bootID, "boot-cp1", "the node did not reboot")

		la := nodeStatus(f.get(setName), "cp1").LastAction
		require.NotNil(t, la)
		assert.False(t, la.Acknowledged)
		assert.False(t, la.Rejected, "a failed forfeit is a transport failure")
		assert.Contains(t, la.Error, "forfeiting etcd leadership: no leader")
		assert.True(t, hasEvent(f.events(), "Warning ActionFailed Reboot on cp1 failed: forfeiting etcd leadership: no leader"))
		assert.False(t, hasEvent(f.events(), "Normal EtcdLeadershipForfeited"))
	})

	t.Run("no forfeit without the flag", func(t *testing.T) {
		f := newFixture(t)
		f.decide.answer = rebooting(rollout.Action{Type: rollout.ActionReboot, Node: "cp1"})

		f.mustReconcile()
		assert.Equal(t, f.talos.callLog(), []string{"Reboot 10.0.0.1"})
		assert.Equal(t, f.talos.node(cpAddr).forfeits, 0)
	})
}

func TestTalosVersionObserved(t *testing.T) {
	f := newFixture(t)
	f.talos.nodes[workerAddr].version = "v1.13.5"
	f.nodes[1].Tokenized = []byte("cfg-w1 talos=v1.14.1")
	f.fetcher.set("rev1", f.nodes)

	f.mustReconcile()
	in := f.decide.last()
	assert.Equal(t, in.Nodes["w1"].TalosVersion, "v1.13.5")
	assert.Empty(t, in.Nodes["cp1"].TalosVersion, "a node that reports no version has none")
	assert.True(t, in.Nodes["cp1"].TalosReachable)

	require.Len(t, in.Desired.Nodes, 2)
	assert.Empty(t, in.Desired.Nodes[0].TalosVersion, "a configuration without an installer image names no version")
	assert.Equal(t, in.Desired.Nodes[1].TalosVersion, "v1.14.1")
}

func TestKubernetesVersionsObserved(t *testing.T) {
	f := newFixture(t)
	f.kube.nodes["w1"] = kubernetes.NodeState{Exists: true, Ready: true, KubeletVersion: "v1.34.2"}
	f.kube.apiServerVersion = "v1.34.2"
	f.nodes[0].Tokenized = []byte("cfg-cp1 kubelet=v1.35.0 apiserver=v1.35.0")
	f.nodes[1].Tokenized = []byte("cfg-w1 kubelet=v1.35.0")
	f.fetcher.set("rev1", f.nodes)
	f.talos.nodes[workerAddr].active = []byte("old kubelet=v1.34.2")

	f.mustReconcile()
	in := f.decide.last()
	assert.Equal(t, in.Nodes["w1"].KubeletVersion, "v1.34.2")
	assert.Equal(t, in.Nodes["w1"].ActiveKubernetes, []rollout.ComponentVersion{
		{Component: rollout.ComponentKubelet, Version: "v1.34.2"},
	})
	assert.Nil(t, in.Nodes["cp1"].ActiveKubernetes, "the active configuration names no image")
	assert.Empty(t, in.Nodes["w1"].APIServerVersion, "only control planes are asked for an API server")
	assert.Equal(t, in.Nodes["cp1"].APIServerVersion, "v1.34.2")

	require.Len(t, in.Desired.Nodes, 2)
	assert.Equal(t, in.Desired.Nodes[0].Kubernetes, []rollout.ComponentVersion{
		{Component: rollout.ComponentKubelet, Version: "v1.35.0"},
		{Component: rollout.ComponentAPIServer, Version: "v1.35.0"},
	})
	assert.Equal(t, in.Desired.Nodes[1].Kubernetes, []rollout.ComponentVersion{
		{Component: rollout.ComponentKubelet, Version: "v1.35.0"},
	})
}

func TestKubernetesVersionsOfInvalidConfiguration(t *testing.T) {
	f := newFixture(t)
	f.nodes[1].Tokenized = []byte("cfg-w1 badkubernetes")
	f.fetcher.set("rev1", f.nodes)

	f.mustReconcile()
	assert.Equal(t, f.decide.calls(), 0, "nothing is decided for a configuration that does not load")
	c := condition(f.get(setName), v1alpha1.ConditionStalled)
	require.NotNil(t, c)
	assert.Equal(t, c.Reason, ReasonInvalidConfiguration)
	assert.Contains(t, c.Message, "node w1")
}

func TestTalosVersionOfInvalidConfiguration(t *testing.T) {
	f := newFixture(t)
	f.nodes[1].Tokenized = []byte("cfg-w1 badversion")
	f.fetcher.set("rev1", f.nodes)

	f.mustReconcile()
	assert.Equal(t, f.decide.calls(), 0, "nothing is decided for a configuration that does not load")
	c := condition(f.get(setName), v1alpha1.ConditionStalled)
	require.NotNil(t, c)
	assert.Equal(t, c.Reason, ReasonInvalidConfiguration)
	assert.Contains(t, c.Message, "node w1")
}
