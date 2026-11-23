package rollout

import (
	"testing"
	"time"

	"github.com/neticdk/go-stdlib/assert"
	"github.com/neticdk/go-stdlib/require"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
)

// assertCommit checks that the decision's only action is a commit of the node
// carrying the boot ID of its try and, when the try is the controller's own,
// its deadline.
func assertCommit(t *testing.T, d Decision, name string) {
	t.Helper()
	require.Len(t, d.Actions, 1)
	a := d.Actions[0]
	assert.Equal(t, a.Type, ActionCommit)
	assert.Equal(t, a.Node, name)
	tr := node(t, d, name).Try
	require.NotNil(t, tr)
	assert.Equal(t, a.ExpectBootID, tr.BootID)
	if tr.CommitDeadline != nil {
		assert.True(t, a.Deadline.Equal(tr.CommitDeadline.Time))
	} else {
		assert.True(t, a.Deadline.IsZero())
	}
}

// triedInput drives a live change to Verifying with the try recorded.
func triedInput(t *testing.T) Input {
	t.Helper()
	in := newInput([]DesiredNode{worker("w1")}, map[string]Observation{"w1": live()})
	d := startNode(t, &in)
	require.Equal(t, d.Actions, acts(try("w1")))
	tr := node(t, d, "w1").Try
	require.NotNil(t, tr)
	assert.Equal(t, tr.BootID, "boot-1")
	assert.True(t, tr.StartedAt.Time.Equal(in.Now))
	require.NotNil(t, tr.CommitDeadline)
	assert.Equal(t, tr.CommitDeadline.Sub(in.Now), tryTimeout-tryMargin)
	in.Status = d.Status
	in.Now = in.Now.Add(5 * time.Second)
	in.Nodes["w1"] = tried()
	d = Decide(in)
	require.Equal(t, node(t, d, "w1").Phase, v1alpha1.NodeVerifying)
	in.Status = d.Status
	return in
}

func TestCommitCarriesTheTryBootIDAndDeadline(t *testing.T) {
	in := triedInput(t)
	in.Now = in.Now.Add(time.Minute)
	d := Decide(in)
	assert.Equal(t, node(t, d, "w1").Phase, v1alpha1.NodeCommitting)
	assertCommit(t, d, "w1")
	assert.Equal(t, d.Actions[0].ExpectBootID, "boot-1")
	assert.False(t, d.Actions[0].Deadline.IsZero())
}

func TestCommitWindowClosedFailsInsteadOfCommitting(t *testing.T) {
	t.Run("in Verifying", func(t *testing.T) {
		in := triedInput(t)
		in.Now = in.Now.Add(tryTimeout) // past the deadline, before the health timeout of this phase
		d := Decide(in)
		assert.Equal(t, count([]Decision{d}, ActionCommit, "w1"), 0)
		assert.Equal(t, node(t, d, "w1").Phase, v1alpha1.NodeFailed)
		assert.Contains(t, node(t, d, "w1").Message, "commit window")
	})
	t.Run("in Committing", func(t *testing.T) {
		in := triedInput(t)
		in.Now = in.Now.Add(time.Minute)
		d := Decide(in)
		require.Equal(t, node(t, d, "w1").Phase, v1alpha1.NodeCommitting)
		// The commit never landed; the retry would fall past the deadline.
		in.Status = d.Status
		in.Now = in.Now.Add(tryTimeout)
		d = Decide(in)
		assert.Equal(t, count([]Decision{d}, ActionCommit, "w1"), 0)
		assert.Equal(t, node(t, d, "w1").Phase, v1alpha1.NodeFailed)
		assert.Contains(t, node(t, d, "w1").Message, "commit window")
	})
}

func TestAdoptedTryCommitsWithBootIDButNoDeadline(t *testing.T) {
	in := newInput([]DesiredNode{worker("w1")}, map[string]Observation{"w1": tried()})
	d := Decide(in)
	in.Status, in.Now = d.Status, in.Now.Add(5*time.Second)
	d = Decide(in)
	require.Equal(t, node(t, d, "w1").Phase, v1alpha1.NodeVerifying)
	tr := node(t, d, "w1").Try
	require.NotNil(t, tr)
	assert.Equal(t, tr.BootID, "boot-1")
	assert.Nil(t, tr.CommitDeadline)

	in.Status, in.Now = d.Status, in.Now.Add(time.Minute)
	d = Decide(in)
	assertCommit(t, d, "w1")
	assert.True(t, d.Actions[0].Deadline.IsZero())
}

func TestHoldsStopNewWorkButNotACommit(t *testing.T) {
	hold := []string{"tuppr TalosUpgrade cluster is in phase Upgrading"}

	t.Run("preflight waits before the dry run", func(t *testing.T) {
		in := newInput([]DesiredNode{worker("w1")}, map[string]Observation{"w1": live()})
		in.Cluster.Holds = hold
		d := Decide(in)
		in.Status, in.Now = d.Status, in.Now.Add(5*time.Second)
		d = Decide(in)
		assert.Equal(t, len(d.Actions), 0)
		assert.Equal(t, node(t, d, "w1").Phase, v1alpha1.NodePreflight)
		assert.Contains(t, node(t, d, "w1").Message, "held: tuppr")
	})
	t.Run("a drain in progress stops", func(t *testing.T) {
		in := drainingInput(t)
		in.Now = in.Now.Add(5 * time.Second)
		in.Cluster.Holds = hold
		d := Decide(in)
		assert.Equal(t, count([]Decision{d}, ActionDrainStep, "w1"), 0)
		assert.Equal(t, node(t, d, "w1").Phase, v1alpha1.NodeDraining)
		assert.Contains(t, node(t, d, "w1").Message, "held")
	})
	t.Run("a staged node does not reboot", func(t *testing.T) {
		in := stagingInput(t)
		in.Now = in.Now.Add(5 * time.Second)
		in.Cluster.Holds = hold
		d := Decide(in)
		assert.Equal(t, count([]Decision{d}, ActionReboot, "w1"), 0)
	})
	t.Run("a verified try is still committed", func(t *testing.T) {
		in := triedInput(t)
		in.Now = in.Now.Add(time.Minute)
		in.Cluster.Holds = hold
		d := Decide(in)
		assertCommit(t, d, "w1")
	})
}

func TestVersionHold(t *testing.T) {
	tests := []struct {
		name    string
		desired string
		node    string
		held    bool
	}{
		{name: "node behind the configuration", desired: "v1.14.1", node: "v1.13.5", held: true},
		{name: "same version", desired: "v1.14.1", node: "v1.14.1"},
		{name: "configuration names no version", desired: "", node: "v1.13.5"},
		{name: "node version unknown", desired: "v1.14.1", node: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dn := worker("w1")
			dn.TalosVersion = tt.desired
			o := live()
			o.TalosVersion = tt.node
			in := newInput([]DesiredNode{dn}, map[string]Observation{"w1": o})
			d := Decide(in)
			in.Status, in.Now = d.Status, in.Now.Add(5*time.Second)
			d = Decide(in)
			if tt.held {
				assert.Equal(t, len(d.Actions), 0)
				assert.Contains(t, node(t, d, "w1").Message, "waiting for the upgrade")
				assert.Equal(t, node(t, d, "w1").TalosVersion, tt.node)
				return
			}
			assert.Equal(t, d.Actions, acts(act(ActionDryRun, "w1")))
		})
	}
}

func TestRebootForfeitsEtcdLeadershipOnlyForAMemberWithPeers(t *testing.T) {
	reboot := func(t *testing.T, in Input) Action {
		t.Helper()
		d := startNode(t, &in)
		require.Equal(t, d.Actions, acts(act(ActionCordon, in.Desired.Nodes[0].Name), act(ActionDrainStep, in.Desired.Nodes[0].Name)))
		name := in.Desired.Nodes[0].Name
		in.Status, in.Now = d.Status, in.Now.Add(5*time.Second)
		obs(&in, name, func(o *Observation) { o.Unschedulable, o.DrainDone = true, true })
		d = Decide(in)
		require.Equal(t, d.Actions, acts(act(ActionApplyStaged, name)))
		in.Status, in.Now = d.Status, in.Now.Add(5*time.Second)
		in.Nodes[name] = staged(in.Nodes[name])
		obs(&in, name, func(o *Observation) { o.Unschedulable, o.DrainDone = true, true })
		d = Decide(in)
		require.Len(t, d.Actions, 1)
		require.Equal(t, d.Actions[0].Type, ActionReboot)
		return d.Actions[0]
	}

	t.Run("worker", func(t *testing.T) {
		assert.False(t, reboot(t, disruptiveInput()).ForfeitEtcd)
	})
	t.Run("control plane among three", func(t *testing.T) {
		in := newInput([]DesiredNode{controlPlane("cp1")}, map[string]Observation{"cp1": etcd(needsReboot("machine.kernel.args"))})
		in.ApprovedDigest, in.Cluster.HoldsLease = digestA, true
		assert.True(t, reboot(t, in).ForfeitEtcd)
	})
}
