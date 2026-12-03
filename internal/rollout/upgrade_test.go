package rollout

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
)

const (
	talosFrom = "v1.14.5"
	talosTo   = "v1.14.7"
	upgrading = v1alpha1.NodeUpgrading
)

// upgradeNode is a worker whose configuration was composed for talosTo while
// it runs talosFrom, and differs only in the installer image.
func upgradeNode(name string) (DesiredNode, Observation) {
	dn := worker(name)
	dn.TalosVersion = talosTo
	dn.Installer = pinnedInstaller(talosTo)
	o := live()
	o.TalosVersion = talosFrom
	o.Changes = []v1alpha1.ConfigChange{{Path: "machine.install.image", Class: classUpgrade}}
	o.ChangeCount = 1
	return dn, o
}

func upgradeInput(names ...string) Input {
	var nodes []DesiredNode
	obs := map[string]Observation{}
	for _, name := range names {
		dn, o := upgradeNode(name)
		nodes = append(nodes, dn)
		obs[name] = o
	}
	in := newInput(nodes, obs)
	in.Policy.TalosUpgrade = v1alpha1.TalosUpgradeController
	in.ApprovedDigest = digestA
	return in
}

// sim plays the controller and the nodes: it feeds each decision's status
// back, records action outcomes as the controller does, and moves the node
// observations as Talos would.
type sim struct {
	t  *testing.T
	in Input
	// pullFails and upgradeFails make a node's pull or upgrade fail;
	// upgradeExit fails it as an installer exit code; fallBack makes a node
	// boot its old version after an upgrade.
	pullFails    map[string]bool
	upgradeFails map[string]int
	upgradeExit  map[string]bool
	fallBack     map[string]bool
	installed    map[string]bool
	boots        int
	// log lists every executed node action as "Type node".
	log []string
}

func newSim(t *testing.T, in Input) *sim {
	return &sim{
		t: t, in: in,
		pullFails: map[string]bool{}, upgradeFails: map[string]int{}, upgradeExit: map[string]bool{},
		fallBack: map[string]bool{}, installed: map[string]bool{},
	}
}

func (s *sim) node(name string) *v1alpha1.NodeStatus {
	for i := range s.in.Status.Nodes {
		if s.in.Status.Nodes[i].Name == name {
			return &s.in.Status.Nodes[i]
		}
	}
	s.t.Fatalf("node %s not in status", name)
	return nil
}

func (s *sim) record(name string, ack bool, err string, rejected bool) {
	n := s.node(name)
	require.NotNil(s.t, n.LastAction, "LastAction of %s", name)
	la := *n.LastAction
	la.Acknowledged, la.Error, la.Rejected = ack, err, rejected
	n.LastAction = &la
}

// step runs one decision and executes its actions.
func (s *sim) step() Decision {
	s.t.Helper()
	d := Decide(s.in)
	s.in.Status = *d.Status.DeepCopy()
	for _, a := range d.Actions {
		if a.Node != "" {
			s.log = append(s.log, string(a.Type)+" "+a.Node)
		}
		o := s.in.Nodes[a.Node]
		switch a.Type {
		case ActionAcquireLease:
			s.in.Cluster.HoldsLease = true
		case ActionReleaseLease:
			s.in.Cluster.HoldsLease = false
		case ActionDryRun:
			s.record(a.Node, true, "", false)
		case ActionPullInstaller:
			u := s.node(a.Node).Upgrade
			require.NotNil(s.t, u, "a pull is issued only for a planned upgrade")
			u.Pulled = !s.pullFails[a.Node]
			if !u.Pulled {
				u.PullError = "pull failed"
			}
		case ActionCordon:
			o.Unschedulable = true
		case ActionDrainStep:
			o.DrainDone = true
		case ActionUpgrade:
			switch {
			case s.upgradeExit[a.Node]:
				s.record(a.Node, false, "installer exited with code 1", true)
			case s.upgradeFails[a.Node] > 0:
				s.upgradeFails[a.Node]--
				s.record(a.Node, false, "talos api unreachable", false)
			default:
				s.installed[a.Node] = true
				s.record(a.Node, true, "", false)
			}
		case ActionReboot:
			s.record(a.Node, true, "", false)
			s.boots++
			o.BootID = fmt.Sprintf("boot-%d", s.boots+1)
			if s.installed[a.Node] && !s.fallBack[a.Node] {
				o.TalosVersion = talosTo
				// The controller re-classes the installer change once the
				// node runs the version it names.
				for i := range o.Changes {
					o.Changes[i].Class = "Ignored"
				}
			}
			s.installed[a.Node] = false
			o.InSync = o.PersistedInSync
		case ActionApplyTry:
			s.record(a.Node, true, "", false)
			o.InSync = true
		case ActionCommit:
			s.record(a.Node, true, "", false)
			o.PersistedInSync = true
		case ActionApplyStaged:
			s.record(a.Node, true, "", false)
			o.PersistedInSync = true
		case ActionUncordon:
			o.Unschedulable = false
		}
		if a.Node != "" {
			s.in.Nodes[a.Node] = o
		}
	}
	s.in.Now = s.in.Now.Add(20 * time.Second)
	return d
}

// until steps until done holds, at most limit times, and returns the last decision.
func (s *sim) until(limit int, done func(Decision) bool) Decision {
	s.t.Helper()
	var d Decision
	for range limit {
		d = s.step()
		if done(d) {
			return d
		}
	}
	s.t.Fatalf("not done after %d steps; rollout %+v; log %v", limit, d.Status.Rollout, s.log)
	return d
}

func nodePhase(d Decision, name string) v1alpha1.NodePhase {
	for _, n := range d.Status.Nodes {
		if n.Name == name {
			return n.Phase
		}
	}
	return ""
}

func nodeMessage(d Decision, name string) string {
	for _, n := range d.Status.Nodes {
		if n.Name == name {
			return n.Message
		}
	}
	return ""
}

func finished(d Decision) bool {
	return d.Status.Rollout != nil && d.Status.Rollout.Phase == rolloutDone
}

func phaseIs(name string, p v1alpha1.NodePhase) func(Decision) bool {
	return func(d Decision) bool { return nodePhase(d, name) == p }
}

func indexOf(t *testing.T, log []string, entry string) int {
	t.Helper()
	i := slices.Index(log, entry)
	require.GreaterOrEqual(t, i, 0, "%q not in %v", entry, log)
	return i
}

func TestUpgradeEndToEnd(t *testing.T) {
	s := newSim(t, upgradeInput("w1", "w2"))
	d := s.until(200, finished)

	for _, name := range []string{"w1", "w2"} {
		assert.Equal(t, talosTo, s.in.Nodes[name].TalosVersion, name)
		assert.False(t, s.in.Nodes[name].Unschedulable, "%s uncordoned", name)
	}
	// Both installers are pulled before the first drain.
	firstCordon := indexOf(t, s.log, "Cordon w1")
	assert.Less(t, indexOf(t, s.log, "PullInstaller w1"), firstCordon)
	assert.Less(t, indexOf(t, s.log, "PullInstaller w2"), firstCordon)
	// Per node: drain, install, reboot, then the configuration for the new
	// version, dry-run first and applied live, and only then the uncordon.
	order := []string{"DrainStep w1", "Upgrade w1", "Reboot w1", "ApplyTry w1", "Commit w1", "Uncordon w1", "Cordon w2"}
	for i := 1; i < len(order); i++ {
		assert.Less(t, indexOf(t, s.log, order[i-1]), indexOf(t, s.log, order[i]), "%s before %s", order[i-1], order[i])
	}
	assert.Equal(t, 1, strings.Count(strings.Join(s.log, "\n"), "DryRun w1"), "a dry run after the upgrade only, %v", s.log)
	assert.Equal(t, 1, strings.Count(strings.Join(s.log, "\n"), "Reboot w1"), "one reboot for an upgrade with a live configuration change")
	for _, n := range d.Status.Nodes {
		assert.Nil(t, n.Upgrade, "upgrade status cleared on %s", n.Name)
	}
}

func TestUpgradeEvents(t *testing.T) {
	s := newSim(t, upgradeInput("w1"))
	var reasons []string
	s.until(100, func(d Decision) bool {
		for _, e := range d.Events {
			reasons = append(reasons, e.Reason)
		}
		return finished(d)
	})
	for _, r := range []string{ReasonNodeDraining, ReasonNodeUpgrading, ReasonNodeRebooting, ReasonNodeUpgraded, ReasonNodeCompleted} {
		assert.Contains(t, reasons, r)
	}
}

func TestUpgradeWithRebootChangeRebootsTwice(t *testing.T) {
	in := upgradeInput("w1")
	obs(&in, "w1", func(o *Observation) { o.NeedsReboot, o.RebootPaths = true, []string{"machine.env"} })
	s := newSim(t, in)
	s.until(200, finished)
	log := strings.Join(s.log, "\n")
	assert.Equal(t, 2, strings.Count(log, "Reboot w1"), "%v", s.log)
	assert.Less(t, indexOf(t, s.log, "Upgrade w1"), indexOf(t, s.log, "ApplyStaged w1"), "the configuration is staged only on the new version")
}

func TestUpgradeGates(t *testing.T) {
	tests := []struct {
		name        string
		edit        func(in *Input)
		wantPhase   v1alpha1.NodePhase
		wantMessage string
		// wantPulls is whether the installer is pulled before the gate stops it.
		wantPulls bool
	}{
		{
			name:        "External policy waits for another tool",
			edit:        func(in *Input) { in.Policy.TalosUpgrade = v1alpha1.TalosUpgradeExternal },
			wantPhase:   preflight,
			wantMessage: "waiting for the upgrade",
		},
		{
			name:        "the default policy is External",
			edit:        func(in *Input) { in.Policy.TalosUpgrade = "" },
			wantPhase:   preflight,
			wantMessage: "waiting for the upgrade",
		},
		{
			name:        "an older version in Git pauses",
			edit:        func(in *Input) { in.Desired.Nodes[0].TalosVersion = "v1.14.1" },
			wantPhase:   paused,
			wantMessage: "does not downgrade Talos",
		},
		{
			name:        "versions that cannot be ordered pause",
			edit:        func(in *Input) { in.Desired.Nodes[0].TalosVersion = "v1.14" },
			wantPhase:   paused,
			wantMessage: "cannot be ordered",
		},
		{
			name:        "without approval the node waits for it",
			edit:        func(in *Input) { in.ApprovedDigest = "" },
			wantPhase:   awaitingAppr,
			wantMessage: "the Talos upgrade from v1.14.5 to v1.14.7 needs a reboot; approve rollout digest " + digestA,
			wantPulls:   true,
		},
		{
			name:        "an approval of another digest does not count",
			edit:        func(in *Input) { in.ApprovedDigest = digestB },
			wantPhase:   awaitingAppr,
			wantMessage: "approve rollout digest",
			wantPulls:   true,
		},
		{
			name:        "rebootPolicy Never pauses",
			edit:        func(in *Input) { in.Policy.RebootPolicy = v1alpha1.RebootPolicyNever },
			wantPhase:   paused,
			wantMessage: "the Talos upgrade to v1.14.7 needs a reboot and reboots are disabled",
			wantPulls:   true,
		},
		{
			name:        "the node the controller runs on is never upgraded",
			edit:        func(in *Input) { in.Cluster.ControllerNode = "w1" },
			wantPhase:   paused,
			wantMessage: "never reboots the node it runs on",
			wantPulls:   true,
		},
		{
			name: "the only control plane is never upgraded",
			edit: func(in *Input) {
				in.Desired.Nodes[0].Role = roleControlPlane
				obs(in, "w1", func(o *Observation) { *o = etcd(*o) })
				in.Cluster.EtcdMembers, in.Cluster.EtcdHealthyMembers = 1, 1
			},
			wantPhase:   paused,
			wantMessage: "single control-plane node",
			wantPulls:   true,
		},
		{
			name:        "etcd without quorum holds the drain",
			edit:        func(in *Input) { in.Cluster.EtcdHealthyMembers = 1 },
			wantPhase:   preflight,
			wantMessage: "waiting for etcd quorum",
			wantPulls:   true,
		},
		{
			name:        "a tuppr upgrade in progress holds before anything",
			edit:        func(in *Input) { in.Cluster.Holds = []string{"TalosUpgrade talos is InProgress"} },
			wantPhase:   preflight,
			wantMessage: "held: TalosUpgrade",
		},
		{
			name: "a Kubernetes downgrade in Git pauses before the upgrade",
			edit: func(in *Input) {
				in.Desired.Nodes[0].Kubernetes = []ComponentVersion{{Component: ComponentKubelet, Version: "v1.34.0"}}
				obs(in, "w1", func(o *Observation) { o.KubeletVersion = "v1.35.0" })
			},
			wantPhase:   paused,
			wantMessage: "could downgrade Kubernetes",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := upgradeInput("w1")
			tt.edit(&in)
			s := newSim(t, in)
			var d Decision
			for range 8 {
				d = s.step()
			}
			assert.Equal(t, tt.wantPhase, nodePhase(d, "w1"))
			assert.Contains(t, nodeMessage(d, "w1"), tt.wantMessage)
			assert.Equal(t, tt.wantPulls, slices.Contains(s.log, "PullInstaller w1"), "pulls: %v", s.log)
			for _, entry := range s.log {
				for _, disruptive := range []string{"Cordon", "DrainStep", "Upgrade", "Reboot", "ApplyTry", "ApplyStaged"} {
					assert.False(t, strings.HasPrefix(entry, disruptive+" "), "unexpected %s", entry)
				}
			}
		})
	}
}

func TestUpgradeNeedsApprovalAndReportsIt(t *testing.T) {
	in := upgradeInput("w1")
	in.ApprovedDigest = ""
	s := newSim(t, in)
	var d Decision
	for range 4 {
		d = s.step()
	}
	assert.Equal(t, rolloutApproval, d.Status.Rollout.Phase)
	assert.True(t, d.Status.Rollout.RequiresReboot)
	c := cond(t, d, v1alpha1.ConditionApprovalRequired)
	assert.Equal(t, condTrue, c.Status)
	assert.Contains(t, c.Message, digestA)
	c = cond(t, d, v1alpha1.ConditionRebootRequired)
	assert.Contains(t, c.Message, "machine.install.image")

	s.in.ApprovedDigest = digestA
	s.until(100, finished)
}

func TestUpgradeDiffOnlyReportsTheUpgrade(t *testing.T) {
	in := upgradeInput("w1")
	in.Mode = v1alpha1.ModeDiffOnly
	d := Decide(in)
	assert.Empty(t, d.Actions)
	n := d.Status.Nodes[0]
	assert.Equal(t, outOfSync, n.Phase)
	assert.True(t, n.RebootRequired)
	assert.Equal(t, []string{"machine.install.image"}, n.RebootPaths)
}

func TestUpgradeInstallerPullFailurePausesBeforeAnyDrain(t *testing.T) {
	s := newSim(t, upgradeInput("w1", "w2"))
	s.pullFails["w2"] = true
	d := s.until(30, phaseIs("w1", paused))
	assert.Contains(t, nodeMessage(d, "w1"), "could not be pulled in 3 attempts on w2: pull failed")
	assert.Equal(t, rolloutPaused, d.Status.Rollout.Phase)
	assert.Equal(t, 3, strings.Count(strings.Join(s.log, "\n"), "PullInstaller w2"))
	assert.Equal(t, 1, strings.Count(strings.Join(s.log, "\n"), "PullInstaller w1"), "a pulled node is not pulled again")
	assert.NotContains(t, s.log, "Cordon w1")
	stall := cond(t, d, v1alpha1.ConditionStalled)
	assert.Equal(t, ReasonInstallerPull, stall.Reason)

	// A resume after the registry is fixed pulls again and goes on.
	s.pullFails["w2"] = false
	s.in.ResumeRequested = true
	s.step()
	s.in.ResumeRequested = false
	s.until(200, finished)
	assert.Equal(t, talosTo, s.in.Nodes["w2"].TalosVersion)
}

func TestUpgradeInstallerExitCodeFailsWithoutRetry(t *testing.T) {
	s := newSim(t, upgradeInput("w1"))
	s.upgradeExit["w1"] = true
	d := s.until(30, phaseIs("w1", failed))
	assert.Contains(t, nodeMessage(d, "w1"), "installer failed: installer exited with code 1")
	assert.Contains(t, nodeMessage(d, "w1"), "stays cordoned")
	for range 5 {
		s.step()
	}
	assert.Equal(t, 1, strings.Count(strings.Join(s.log, "\n"), "Upgrade w1"), "never retried: %v", s.log)
	assert.NotContains(t, s.log, "Reboot w1")
}

func TestUpgradeTransportFailureIsRetried(t *testing.T) {
	s := newSim(t, upgradeInput("w1"))
	s.upgradeFails["w1"] = 2
	s.until(100, finished)
	assert.Equal(t, 3, strings.Count(strings.Join(s.log, "\n"), "Upgrade w1"), "%v", s.log)
	assert.Equal(t, talosTo, s.in.Nodes["w1"].TalosVersion)
}

func TestUpgradeTransportFailuresGiveUp(t *testing.T) {
	s := newSim(t, upgradeInput("w1"))
	s.upgradeFails["w1"] = 5
	d := s.until(30, phaseIs("w1", failed))
	assert.Contains(t, nodeMessage(d, "w1"), "did not succeed in 3 attempts")
}

func TestUpgradeFallBackFailsTheNode(t *testing.T) {
	s := newSim(t, upgradeInput("w1"))
	s.fallBack["w1"] = true
	d := s.until(50, phaseIs("w1", failed))
	assert.Contains(t, nodeMessage(d, "w1"), "booted Talos v1.14.5 instead of v1.14.7")
	assert.NotContains(t, s.log, "ApplyTry w1", "no configuration for the new version on the old one")
}

func TestUpgradeIsRepeatedAfterARestartMidInstall(t *testing.T) {
	s := newSim(t, upgradeInput("w1"))
	s.until(30, phaseIs("w1", upgrading))
	// The controller died before it recorded the outcome: LastAction is the
	// issued upgrade, neither acknowledged nor failed.
	n := s.node("w1")
	require.Equal(t, string(ActionUpgrade), n.LastAction.Type)
	la := *n.LastAction
	la.Acknowledged = false
	la.IssuedAt = metav1.NewTime(s.in.Now)
	n.LastAction = &la
	s.installed["w1"] = false

	d := Decide(s.in)
	assert.Empty(t, d.Actions, "not before the retry delay")
	s.in.Now = s.in.Now.Add(applyRetryDelay)
	d = Decide(s.in)
	require.Len(t, d.Actions, 1)
	assert.Equal(t, ActionUpgrade, d.Actions[0].Type)
	assert.Equal(t, int32(2), d.Status.Nodes[0].LastAction.Attempt)
}

func TestUpgradeStatusIsPersistedBeforeTheAction(t *testing.T) {
	s := newSim(t, upgradeInput("w1"))
	var d Decision
	for range 30 {
		d = Decide(s.in)
		if slices.ContainsFunc(d.Actions, func(a Action) bool { return a.Type == ActionUpgrade }) {
			break
		}
		s.step()
	}
	n := d.Status.Nodes[0]
	require.NotNil(t, n.LastAction)
	assert.Equal(t, string(ActionUpgrade), n.LastAction.Type)
	assert.Equal(t, upgrading, n.Phase)
	require.NotNil(t, n.Upgrade)
	assert.Equal(t, talosFrom, n.Upgrade.From)
	assert.Equal(t, talosTo, n.Upgrade.To)
	assert.True(t, n.Upgrade.Pulled)
	assert.True(t, n.CordonedByController)
}

func TestUpgradeInFlightIsNeitherReissuedNorTimedOut(t *testing.T) {
	s := newSim(t, upgradeInput("w1"))
	s.until(30, phaseIs("w1", upgrading))
	n := s.node("w1")
	la := *n.LastAction
	la.Acknowledged = false
	n.LastAction = &la
	s.installed["w1"] = false
	s.in.InFlight = map[string][]ActionType{"w1": {ActionUpgrade}}

	// Past the retry delay and the reboot timeout from the drain, the install
	// still runs: nothing is issued and the node does not fail.
	s.in.Now = s.in.Now.Add(defaultRebootTimeout + time.Minute)
	d := Decide(s.in)
	assert.Empty(t, d.Actions)
	assert.Equal(t, upgrading, nodePhase(d, "w1"))
	assert.Equal(t, int32(1), d.Status.Nodes[0].LastAction.Attempt)
	assert.Contains(t, nodeMessage(d, "w1"), "installing Talos v1.14.7")
	assert.Equal(t, requeueFast, d.RequeueAfter)

	// Once the result is recorded the rollout goes on to the reboot.
	s.in.InFlight = nil
	s.in.Status = *d.Status.DeepCopy()
	s.record("w1", true, "", false)
	s.installed["w1"] = true
	s.until(30, finished)
	assert.Equal(t, 1, strings.Count(strings.Join(s.log, "\n"), "Upgrade w1"), "%v", s.log)
}

func TestPullInFlightIsNotReissued(t *testing.T) {
	in := upgradeInput("w1", "w2")
	var d Decision
	for range 5 {
		d = Decide(in)
		in.Status = *d.Status.DeepCopy()
		if slices.ContainsFunc(d.Actions, func(a Action) bool { return a.Type == ActionPullInstaller }) {
			break
		}
	}
	require.Equal(t, 2, len(slices.DeleteFunc(slices.Clone(d.Actions), func(a Action) bool { return a.Type != ActionPullInstaller })))
	in.InFlight = map[string][]ActionType{"w1": {ActionPullInstaller}, "w2": {ActionPullInstaller}}

	for range 10 {
		in.Now = in.Now.Add(applyRetryDelay)
		d = Decide(in)
		assert.Empty(t, d.Actions)
		in.Status = *d.Status.DeepCopy()
	}
	for _, n := range d.Status.Nodes {
		assert.Equal(t, int32(1), n.Upgrade.PullAttempts, n.Name)
	}
	assert.Contains(t, nodeMessage(d, "w1"), "pulling the Talos installer on w1, w2")
}

func TestUpgradeInterruptedAfterTheRebootTimeoutIsRepeated(t *testing.T) {
	s := newSim(t, upgradeInput("w1"))
	s.until(30, phaseIs("w1", upgrading))
	n := s.node("w1")
	la := *n.LastAction
	la.Acknowledged = false
	n.LastAction = &la
	s.installed["w1"] = false
	// The install ran for longer than the reboot timeout, then the
	// controller restarted: nothing runs any more.
	s.in.Now = n.PhaseStartTime.Add(defaultRebootTimeout + time.Minute)

	d := Decide(s.in)
	require.Len(t, d.Actions, 1)
	assert.Equal(t, ActionUpgrade, d.Actions[0].Type)
	assert.Equal(t, int32(2), d.Status.Nodes[0].LastAction.Attempt)

	// A node that does not answer cannot be installed again, and fails.
	o := s.in.Nodes["w1"]
	o.TalosReachable = false
	s.in.Nodes["w1"] = o
	d = Decide(s.in)
	assert.Equal(t, failed, nodePhase(d, "w1"))
	assert.Contains(t, nodeMessage(d, "w1"), "not installed within")
}
