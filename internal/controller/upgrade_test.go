package controller

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
	"github.com/containdk/talos-machineconfig-controller/internal/diff"
	"github.com/containdk/talos-machineconfig-controller/internal/rollout"
	"github.com/containdk/talos-machineconfig-controller/internal/talos"
	"github.com/containdk/talos-machineconfig-controller/pkg/machineconfig"
)

const testInstaller = "registry.example/installer:v1.14.7"

// upgradeFixture serves configurations that name testInstaller and Talos
// v1.14.7, on nodes that run v1.14.5.
func upgradeFixture(t *testing.T) *fixture {
	f := newFixture(t)
	f.nodes = []machineconfig.NodeConfig{
		{Node: machineconfig.Node{Name: "cp1", Role: machineconfig.RoleControlPlane, Address: cpAddr}, Tokenized: []byte("cfg-cp1 talos=v1.14.7 installer=" + testInstaller)},
		{Node: machineconfig.Node{Name: "w1", Role: machineconfig.RoleWorker, Address: workerAddr}, Tokenized: []byte("cfg-w1 talos=v1.14.7 installer=" + testInstaller)},
	}
	f.fetcher.set("rev1", f.nodes)
	f.talos.nodes[cpAddr].version = "v1.14.5"
	f.talos.nodes[workerAddr].version = "v1.14.5"
	return f
}

// withUpgrade answers Decide with both nodes planning the upgrade, w1 in
// the given phase with lastAction set, and the given actions.
func withUpgrade(phase v1alpha1.NodePhase, last rollout.ActionType, actions ...rollout.Action) func(rollout.Input) rollout.Decision {
	return func(in rollout.Input) rollout.Decision {
		d := progressing(actions...)(in)
		for i := range d.Status.Nodes {
			d.Status.Nodes[i].Upgrade = &v1alpha1.UpgradeStatus{From: "v1.14.5", To: "v1.14.7", PullAttempts: 1}
		}
		d.Status.Nodes[1].Phase = phase
		if last != "" {
			d.Status.Nodes[1].LastAction = &v1alpha1.NodeAction{Type: string(last), Attempt: 1, IssuedAt: metav1.NewTime(in.Now)}
		}
		return d
	}
}

func TestPullInstaller(t *testing.T) {
	t.Run("records the pull on each node's upgrade status", func(t *testing.T) {
		f := upgradeFixture(t)
		f.decide.answer = withUpgrade(v1alpha1.NodePreflight, "",
			rollout.Action{Type: rollout.ActionPullInstaller, Node: "cp1"},
			rollout.Action{Type: rollout.ActionPullInstaller, Node: "w1"})

		f.mustReconcile()
		assert.Equal(t, []string{"PullImage 10.0.0.1 " + testInstaller, "PullImage 10.0.0.2 " + testInstaller}, f.talos.callLog())
		set := f.get(setName)
		for _, name := range []string{"cp1", "w1"} {
			u := nodeStatus(set, name).Upgrade
			require.NotNil(t, u)
			assert.True(t, u.Pulled, name)
			assert.Empty(t, u.PullError, name)
		}
	})

	t.Run("a failed pull is recorded and the next node still pulls", func(t *testing.T) {
		f := upgradeFixture(t)
		f.talos.nodes[cpAddr].unreachable = true
		f.decide.answer = withUpgrade(v1alpha1.NodePreflight, "",
			rollout.Action{Type: rollout.ActionPullInstaller, Node: "cp1"},
			rollout.Action{Type: rollout.ActionPullInstaller, Node: "w1"})

		f.mustReconcile()
		assert.Contains(t, f.talos.callLog(), "PullImage 10.0.0.2 "+testInstaller)
		set := f.get(setName)
		assert.False(t, nodeStatus(set, "cp1").Upgrade.Pulled)
		assert.NotEmpty(t, nodeStatus(set, "cp1").Upgrade.PullError)
		assert.True(t, nodeStatus(set, "w1").Upgrade.Pulled)
		assert.True(t, hasEvent(f.events(), "Warning ActionFailed PullInstaller on cp1 failed"))
	})

	t.Run("a configuration without a versioned installer pulls nothing", func(t *testing.T) {
		f := newFixture(t)
		f.decide.answer = withUpgrade(v1alpha1.NodePreflight, "", rollout.Action{Type: rollout.ActionPullInstaller, Node: "w1"})

		f.mustReconcile()
		assert.Empty(t, f.talos.callLog())
		assert.Contains(t, nodeStatus(f.get(setName), "w1").Upgrade.PullError, "names no versioned installer image")
	})
}

func TestUpgradeAction(t *testing.T) {
	t.Run("pulls, installs, and is acknowledged", func(t *testing.T) {
		f := upgradeFixture(t)
		f.decide.answer = withUpgrade(v1alpha1.NodeUpgrading, rollout.ActionUpgrade, rollout.Action{Type: rollout.ActionUpgrade, Node: "w1"})

		f.mustReconcile()
		assert.Equal(t, []string{"PullImage 10.0.0.2 " + testInstaller, "Upgrade 10.0.0.2 " + testInstaller}, f.talos.callLog())
		assert.Equal(t, "v1.14.7", f.talos.node(workerAddr).installed)
		la := nodeStatus(f.get(setName), "w1").LastAction
		require.NotNil(t, la)
		assert.True(t, la.Acknowledged)
		assert.False(t, la.Rejected)
	})

	t.Run("an installer exit code is recorded as a rejection", func(t *testing.T) {
		f := upgradeFixture(t)
		f.talos.nodes[workerAddr].upgradeErr = fmt.Errorf("node 10.0.0.2: upgrade: %w", talos.ErrUpgradeFailed)
		f.decide.answer = withUpgrade(v1alpha1.NodeUpgrading, rollout.ActionUpgrade, rollout.Action{Type: rollout.ActionUpgrade, Node: "w1"})

		f.mustReconcile()
		la := nodeStatus(f.get(setName), "w1").LastAction
		require.NotNil(t, la)
		assert.False(t, la.Acknowledged)
		assert.True(t, la.Rejected)
		assert.Contains(t, la.Error, "installer exited non-zero")
	})

	t.Run("a transport failure is not a rejection", func(t *testing.T) {
		f := upgradeFixture(t)
		f.talos.nodes[workerAddr].upgradeErr = fmt.Errorf("node 10.0.0.2: upgrade: %w", talos.ErrUnreachable)
		f.decide.answer = withUpgrade(v1alpha1.NodeUpgrading, rollout.ActionUpgrade, rollout.Action{Type: rollout.ActionUpgrade, Node: "w1"})

		f.mustReconcile()
		la := nodeStatus(f.get(setName), "w1").LastAction
		require.NotNil(t, la)
		assert.False(t, la.Rejected)
		assert.NotEmpty(t, la.Error)
	})
}

func TestUpgradeChangeClassFollowsTheNodeVersion(t *testing.T) {
	f := upgradeFixture(t)
	f.talos.nodes[cpAddr].version = "v1.14.7"
	f.r.Compare = func(_, _ []byte) (diff.Result, error) {
		return diff.Result{Changes: []diff.Change{{Path: "machine.install.image", Class: diff.Upgrade}}}, nil
	}

	f.mustReconcile()
	require.Equal(t, 1, f.decide.calls())
	in := f.decide.inputs[0]
	assert.Equal(t, []v1alpha1.ConfigChange{{Path: "machine.install.image", Class: string(diff.Ignored)}}, in.Nodes["cp1"].Changes,
		"a node that runs the version needs no upgrade")
	assert.Equal(t, []v1alpha1.ConfigChange{{Path: "machine.install.image", Class: string(diff.Upgrade)}}, in.Nodes["w1"].Changes)
	assert.False(t, in.Nodes["w1"].NeedsReboot, "the upgrade is planned from the versions, not from the class")
}
