package rollout

import (
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
	"github.com/containdk/talos-machineconfig-controller/internal/window"
)

// With the default timeouts a drain and reboot takes up to 30m of drain,
// then 10m of staging, 20m of reboot, 10m of recovery and 10m of
// verification.
const (
	rebootOperation  = 80 * time.Minute
	rebootAfterDrain = 50 * time.Minute
)

// ranges is a window of absolute ranges, each given relative to t0.
func ranges(spans ...[2]time.Duration) v1alpha1.UpgradeWindow {
	var w v1alpha1.UpgradeWindow
	for _, s := range spans {
		w.Ranges = append(w.Ranges, v1alpha1.WindowRange{
			Start: metav1.NewTime(t0.Add(s[0])),
			End:   metav1.NewTime(t0.Add(s[1])),
		})
	}
	return w
}

func withWindow(t *testing.T, in *Input, w v1alpha1.UpgradeWindow) {
	t.Helper()
	s, err := window.New(time.UTC, &w)
	require.NoError(t, err)
	in.Window = s
}

func TestTimingsOfAnOperation(t *testing.T) {
	tm := timingsFor(v1alpha1.RolloutPolicy{})
	assert.Equal(t, rebootOperation, tm.operation(false))
	assert.Equal(t, rebootAfterDrain, tm.afterDrain(false))
	// The install is bounded by the reboot timeout, then the reboot and
	// the recovery on the new version.
	assert.Equal(t, 80*time.Minute, tm.operation(true))
	assert.Equal(t, 50*time.Minute, tm.afterDrain(true))
}

// A drain and reboot starts only when the window stays open long enough for
// it to finish within its timeouts.
func TestWindowGatesTheStartOfADrain(t *testing.T) {
	tests := []struct {
		name       string
		window     *v1alpha1.UpgradeWindow
		windowErr  string
		approved   bool
		wantPhase  v1alpha1.NodePhase
		wantAction []Action
		wantStall  string
		wantMsg    []string
		requeue    time.Duration
	}{
		{
			name:       "no window",
			approved:   true,
			wantPhase:  preflight,
			wantAction: acts(act(ActionAcquireLease, "")),
			requeue:    requeueSlow,
		},
		{
			name:       "open long enough",
			window:     new(ranges([2]time.Duration{-time.Hour, 2 * time.Hour})),
			approved:   true,
			wantPhase:  preflight,
			wantAction: acts(act(ActionAcquireLease, "")),
			requeue:    requeueSlow,
		},
		{
			name:      "open with too little left",
			window:    new(ranges([2]time.Duration{-time.Hour, time.Hour}, [2]time.Duration{24 * time.Hour, 30 * time.Hour})),
			approved:  true,
			wantPhase: preflight,
			wantMsg: []string{
				"waiting for the upgrade window: the drain and reboot of w1 takes up to 1h20m0s",
				"the window closes at 2026-10-15 13:00 UTC", "it can start at 2026-10-16 12:00 UTC",
			},
			requeue: maxWindowRequeue,
		},
		{
			name:      "closed, opens soon",
			window:    new(ranges([2]time.Duration{2 * time.Minute, 3 * time.Hour})),
			approved:  true,
			wantPhase: preflight,
			wantMsg:   []string{"the window is closed", "it can start at 2026-10-15 12:02 UTC"},
			requeue:   2*time.Minute - 10*time.Second,
		},
		{
			name:      "no window ahead is long enough",
			window:    new(ranges([2]time.Duration{time.Hour, 2 * time.Hour})),
			approved:  true,
			wantPhase: paused,
			wantStall: ReasonWindowTooShort,
			wantMsg:   []string{"takes up to 1h20m0s", "no upgrade window in the next 14 days"},
		},
		{
			name:      "window cannot be used",
			windowErr: `unknown time zone "Mars/Olympus_Mons"`,
			approved:  true,
			wantPhase: paused,
			wantStall: ReasonWindowInvalid,
			wantMsg:   []string{`unknown time zone "Mars/Olympus_Mons"`},
		},
		{
			name:      "approval is asked for while the window is closed",
			window:    new(ranges([2]time.Duration{time.Hour, 3 * time.Hour})),
			wantPhase: awaitingAppr,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := disruptiveInput()
			// Without the lease, a node cleared to start asks for it; one that
			// waits for the window must not take the cluster's lease.
			in.Cluster.HoldsLease = false
			if !tt.approved {
				in.ApprovedDigest = ""
			}
			if tt.window != nil {
				withWindow(t, &in, *tt.window)
			}
			in.WindowError = tt.windowErr
			d := startNode(t, &in)

			assert.Equal(t, tt.wantAction, d.Actions)
			assert.Equal(t, tt.wantPhase, node(t, d, "w1").Phase)
			for _, m := range tt.wantMsg {
				assert.Contains(t, node(t, d, "w1").Message, m)
			}
			if tt.wantStall != "" {
				assert.Equal(t, tt.wantStall, cond(t, d, v1alpha1.ConditionStalled).Reason)
			}
			if tt.wantPhase != paused && tt.wantPhase != awaitingAppr {
				assert.Equal(t, tt.requeue, d.RequeueAfter)
			}
		})
	}
}

func TestWindowDoesNotGateALiveChange(t *testing.T) {
	in := newInput([]DesiredNode{worker("w1")}, map[string]Observation{"w1": live()})
	withWindow(t, &in, ranges([2]time.Duration{time.Hour, 2 * time.Hour}))
	d := startNode(t, &in)
	assert.Equal(t, acts(try("w1")), d.Actions)
	assert.Equal(t, applying, node(t, d, "w1").Phase)
}

func TestWindowGatesATalosUpgrade(t *testing.T) {
	in := upgradeInput("w1")
	withWindow(t, &in, ranges([2]time.Duration{time.Hour, 3 * time.Hour}))
	s := newSim(t, in)
	d := s.until(20, func(d Decision) bool {
		return nodePhase(d, "w1") == preflight && d.RequeueAfter == maxWindowRequeue
	})
	assert.Contains(t, nodeMessage(d, "w1"), "the drain and Talos upgrade of w1 takes up to 1h20m0s")
	assert.Contains(t, s.log, "PullInstaller w1", "the installer is pulled outside the window")
	assert.NotContains(t, s.log, "Cordon w1")

	s.in.Now = t0.Add(time.Hour)
	s.until(200, finished)
	assert.Contains(t, s.log, "Upgrade w1")
}

func TestWindowGatesAKubernetesStep(t *testing.T) {
	s := newKubeSim(t, threeControlPlanes())
	s.approveOn = true
	withWindow(t, &s.in, ranges([2]time.Duration{time.Hour, 4 * time.Hour}))

	d := s.run(150) // 50 minutes
	assert.Empty(t, s.tries, "no step starts before the window opens")
	require.NotNil(t, d.Status.Rollout)
	assert.Contains(t, d.Status.Rollout.Message, "waiting for the upgrade window: the APIServer step on cp1 takes up to 22m30s")

	d = s.run(800)
	require.Equal(t, rolloutDone, d.Status.Rollout.Phase, d.Status.Rollout.Message)
	assert.Len(t, s.tries, 12)
}

// A node drained, or being drained, when the window's cutoff passes and
// whose stage has not started is uncordoned and waits for the next window.
func TestWindowCutoffReturnsADrainedNodeToService(t *testing.T) {
	tests := []struct {
		name      string
		drainDone bool
		// operatorCordon marks a node someone else cordoned before the drain.
		operatorCordon bool
	}{
		{name: "drained", drainDone: true},
		{name: "still draining"},
		{name: "cordoned by someone else", drainDone: true, operatorCordon: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := disruptiveInput()
			// Open until t0+2h, and again from t0+5h to t0+8h.
			withWindow(t, &in, ranges([2]time.Duration{-time.Hour, 2 * time.Hour}, [2]time.Duration{5 * time.Hour, 8 * time.Hour}))
			if tt.operatorCordon {
				obs(&in, "w1", func(o *Observation) { o.Unschedulable = true })
				d := startNode(t, &in)
				require.Equal(t, acts(act(ActionDrainStep, "w1")), d.Actions)
				in.Status = d.Status
			} else {
				in = drainingInputWith(t, in)
			}
			require.Equal(t, !tt.operatorCordon, node(t, Decision{Status: in.Status}, "w1").CordonedByController)

			// Less than the 50 minutes a reboot needs after the drain remain.
			in.Now = t0.Add(time.Hour + 15*time.Minute)
			obs(&in, "w1", func(o *Observation) { o.DrainDone = tt.drainDone })
			d := Decide(in)
			wantActions := acts(act(ActionUncordon, "w1"))
			if tt.operatorCordon {
				wantActions = nil
			}
			assert.Equal(t, wantActions, d.Actions)
			assert.Equal(t, preflight, node(t, d, "w1").Phase)
			assert.Contains(t, node(t, d, "w1").Message, "the upgrade window does not leave the 50m0s the reboot needs after the drain")
			assert.Equal(t, []string{ReasonWindowClosed}, reasons(d))
			assert.Equal(t, progressing, d.Status.Rollout.Phase)
			in.Status = d.Status

			if tt.operatorCordon {
				return
			}
			// The uncordon failed: the node is still unschedulable. The dry
			// run runs again first.
			in.Now = in.Now.Add(5 * time.Second)
			d = Decide(in)
			assert.Equal(t, acts(act(ActionDryRun, "w1")), d.Actions)
			in.Status = *d.Status.DeepCopy()
			ackDryRuns(&in.Status)

			in.Now = in.Now.Add(5 * time.Second)
			d = Decide(in)
			assert.Equal(t, acts(act(ActionUncordon, "w1")), d.Actions, "the uncordon is retried while the node waits")
			assert.True(t, node(t, d, "w1").CordonedByController)
			assert.Contains(t, node(t, d, "w1").Message, "it can start at 2026-10-15 17:00 UTC")
			in.Status = d.Status

			obs(&in, "w1", func(o *Observation) { o.Unschedulable, o.DrainDone = false, false })
			in.Now = in.Now.Add(5 * time.Second)
			d = Decide(in)
			assert.Empty(t, d.Actions)
			assert.False(t, node(t, d, "w1").CordonedByController, "the node serves while it waits")
			assert.Equal(t, preflight, node(t, d, "w1").Phase)
			in.Status = d.Status

			in.Now = t0.Add(5 * time.Hour)
			d = Decide(in)
			assert.Equal(t, acts(act(ActionCordon, "w1"), act(ActionDrainStep, "w1")), d.Actions, "drained again in the next window")
			assert.True(t, node(t, d, "w1").CordonedByController)
		})
	}
}

// drainingInputWith is drainingInput for a prepared input.
func drainingInputWith(t *testing.T, in Input) Input {
	t.Helper()
	d := startNode(t, &in)
	require.Equal(t, acts(act(ActionCordon, "w1"), act(ActionDrainStep, "w1")), d.Actions)
	in.Status = d.Status
	obs(&in, "w1", func(o *Observation) { o.Unschedulable = true })
	return in
}

// A node whose stage has landed finishes its reboot and verification after
// the window closes.
func TestWindowCutoffLetsAStagedNodeFinish(t *testing.T) {
	in := disruptiveInput()
	withWindow(t, &in, ranges([2]time.Duration{-time.Hour, 2 * time.Hour}))
	in = drainingInputWith(t, in)
	in.Now = in.Now.Add(5 * time.Second)
	obs(&in, "w1", func(o *Observation) { o.DrainDone = true })
	d := Decide(in)
	require.Equal(t, acts(act(ActionApplyStaged, "w1")), d.Actions)
	in.Status = d.Status
	in.Nodes["w1"] = staged(in.Nodes["w1"])

	in.Now = t0.Add(3 * time.Hour) // closed
	d = Decide(in)
	assert.Equal(t, acts(act(ActionReboot, "w1")), d.Actions)
	in.Status = d.Status

	in.Now = in.Now.Add(time.Minute)
	obs(&in, "w1", func(o *Observation) { o.BootID, o.InSync = "boot-2", true })
	d = Decide(in)
	assert.Equal(t, verifying, node(t, d, "w1").Phase)
	in.Status = d.Status

	in.Now = in.Now.Add(2 * time.Minute)
	d = Decide(in)
	assert.Equal(t, completed, node(t, d, "w1").Phase)
	assert.Equal(t, acts(act(ActionUncordon, "w1")), d.Actions)
}

// A node uncordoned while staged goes back to Draining; its stage has landed,
// so the cutoff does not return it to service.
func TestWindowCutoffDoesNotStopARedrainAfterTheStage(t *testing.T) {
	in := disruptiveInput()
	withWindow(t, &in, ranges([2]time.Duration{-time.Hour, 2 * time.Hour}))
	in = drainingInputWith(t, in)
	in.Now = in.Now.Add(5 * time.Second)
	obs(&in, "w1", func(o *Observation) { o.DrainDone = true })
	d := Decide(in)
	in.Status = d.Status
	in.Nodes["w1"] = staged(in.Nodes["w1"])
	obs(&in, "w1", func(o *Observation) { o.Unschedulable, o.DrainDone = false, false })

	in.Now = t0.Add(3 * time.Hour)
	d = Decide(in)
	assert.Equal(t, draining, node(t, d, "w1").Phase)
	assert.Equal(t, acts(act(ActionCordon, "w1"), act(ActionDrainStep, "w1")), d.Actions)
}

func TestWindowCutoffLetsAnInstalledTalosUpgradeFinish(t *testing.T) {
	in := upgradeInput("w1")
	withWindow(t, &in, ranges([2]time.Duration{-time.Hour, 2 * time.Hour}))
	s := newSim(t, in)
	s.until(40, func(Decision) bool { return s.installed["w1"] })
	s.in.Now = t0.Add(3 * time.Hour)
	d := s.until(200, finished)
	assert.Contains(t, s.log, "Reboot w1")
	assert.Equal(t, talosTo, s.in.Nodes["w1"].TalosVersion)
	assert.Empty(t, reasonsOf(d, ReasonWindowClosed))
}

func reasonsOf(d Decision, reason string) []string {
	var out []string
	for _, e := range d.Events {
		if e.Reason == reason {
			out = append(out, e.Message)
		}
	}
	return out
}

// A node that does not come back is held for an operator, open window or not.
func TestFailedNodeIsHeldWhateverTheWindow(t *testing.T) {
	in := disruptiveInput()
	withWindow(t, &in, ranges([2]time.Duration{-time.Hour, 2 * time.Hour}, [2]time.Duration{5 * time.Hour, 8 * time.Hour}))
	in = drainingInputWith(t, in)
	in.Now = in.Now.Add(5 * time.Second)
	obs(&in, "w1", func(o *Observation) { o.DrainDone = true })
	d := Decide(in)
	in.Status = d.Status
	in.Nodes["w1"] = staged(in.Nodes["w1"])
	in.Now = in.Now.Add(5 * time.Second)
	d = Decide(in)
	require.Equal(t, acts(act(ActionReboot, "w1")), d.Actions)
	in.Status = d.Status
	obs(&in, "w1", func(o *Observation) { o.TalosReachable = false })

	in.Now = in.Now.Add(21 * time.Minute)
	d = Decide(in)
	require.Equal(t, failed, node(t, d, "w1").Phase)
	in.Status = d.Status

	for _, at := range []time.Duration{time.Hour, 3 * time.Hour, 6 * time.Hour} {
		in.Now = t0.Add(at)
		d = Decide(in)
		assert.Equal(t, failed, node(t, d, "w1").Phase, "at t0+%s", at)
		assert.Empty(t, d.Actions, "at t0+%s", at)
		assert.True(t, node(t, d, "w1").CordonedByController, "a failed node stays cordoned")
		assert.Equal(t, ReasonNodeFailed, cond(t, d, v1alpha1.ConditionStalled).Reason)
	}
}

func TestWindowStatus(t *testing.T) {
	tm := func(d time.Duration) *metav1.Time {
		x := metav1.NewTime(t0.Add(d))
		return &x
	}
	tests := []struct {
		name      string
		window    *v1alpha1.UpgradeWindow
		windowErr string
		want      *v1alpha1.WindowStatus
	}{
		{name: "no window"},
		{
			name:   "open",
			window: new(ranges([2]time.Duration{-time.Hour, time.Hour}, [2]time.Duration{24 * time.Hour, 25 * time.Hour})),
			want:   &v1alpha1.WindowStatus{Open: true, ClosesAt: tm(time.Hour), NextOpening: tm(24 * time.Hour)},
		},
		{
			name:   "closed",
			window: new(ranges([2]time.Duration{time.Hour, 2 * time.Hour})),
			want:   &v1alpha1.WindowStatus{NextOpening: tm(time.Hour)},
		},
		{
			name:   "never opens again",
			window: new(ranges([2]time.Duration{-2 * time.Hour, -time.Hour})),
			want:   &v1alpha1.WindowStatus{},
		},
		{
			name:      "cannot be used",
			windowErr: `unknown time zone "Mars/Olympus_Mons"`,
			want:      &v1alpha1.WindowStatus{Message: `unknown time zone "Mars/Olympus_Mons"`},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := newInput([]DesiredNode{worker("w1")}, map[string]Observation{"w1": healthy()})
			if tt.window != nil {
				withWindow(t, &in, *tt.window)
			}
			in.WindowError = tt.windowErr
			d := Decide(in)
			assert.Equal(t, tt.want, d.Status.Window)
		})
	}
}

// The window is checked before the approval is claimed and before the
// leader hands its own node over, so neither happens for a drain that
// cannot start yet: the run is named when it starts, and no process
// restarts only to wait for the window.
func TestClosedWindowNeitherClaimsTheApprovalNorHandsOver(t *testing.T) {
	tests := []struct {
		name string
		in   func() Input
		// opened are the actions once the window opens.
		opened []Action
	}{
		{name: "claim", in: disruptiveInput, opened: acts(act(ActionCordon, "w1"), act(ActionDrainStep, "w1"))},
		{name: "handover", in: ownNodeInput, opened: acts(act(ActionHandOver, ""))},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := tt.in()
			withWindow(t, &in, ranges([2]time.Duration{time.Hour, 4 * time.Hour}))
			d := startNode(t, &in)
			assert.Empty(t, d.Actions)
			assert.Equal(t, preflight, node(t, d, "w1").Phase)
			assert.Contains(t, node(t, d, "w1").Message, "waiting for the upgrade window")
			require.NotNil(t, d.Status.Rollout)
			assert.Nil(t, d.Status.Rollout.Approval, "no claim while the window is closed")
			assert.Nil(t, d.Status.Rollout.Handover, "no handover while the window is closed")

			in.Status, in.Now = d.Status, t0.Add(time.Hour)
			d = Decide(in)
			assert.Equal(t, tt.opened, d.Actions)
			if tt.name == "claim" {
				require.NotNil(t, d.Status.Rollout.Approval)
				assert.Equal(t, t0.Add(time.Hour), d.Status.Rollout.Approval.ClaimedAt.Time)
			}
		})
	}
}

// A held rollout resumes by the rules of its phase, not the window: a node
// whose install started finishes its upgrade although the window closed
// while the rollout was held, and is not drained a second time.
func TestResumeAfterAHoldFinishesAnInstallOutsideTheWindow(t *testing.T) {
	in := upgradeInput("w1")
	withWindow(t, &in, ranges([2]time.Duration{-time.Hour, 3 * time.Hour}))
	s := newSim(t, in)
	// The install's call is cut off, as by a restart of the controller.
	s.upgradeFails["w1"] = 1
	s.until(50, func(Decision) bool { return slices.Contains(s.log, "Upgrade w1") })
	require.Equal(t, v1alpha1.NodeUpgrading, s.node("w1").Phase)

	// A new process takes over, and the window closes while it is held.
	s.in.Replica.Adopting = true
	withWindow(t, &s.in, ranges([2]time.Duration{10 * time.Hour, 14 * time.Hour}))
	d := s.step()
	require.NotNil(t, d.Status.Rollout.Hold)
	assert.Equal(t, ReasonTakeoverUnverified, d.Status.Rollout.Hold.Reason)
	assert.Empty(t, d.Actions)

	s.in.Replica.Adopting = false
	s.in.ResumeRequested = true
	d = s.step()
	s.in.ResumeRequested = false
	assert.Nil(t, d.Status.Rollout.Hold)

	s.until(200, finished)
	assert.Equal(t, 2, countOf(s.log, "Upgrade w1"), "the install is repeated once; %v", s.log)
	assert.Equal(t, 1, countOf(s.log, "Cordon w1"), "the node is drained once; %v", s.log)
	assert.Equal(t, 1, countOf(s.log, "Reboot w1"), "%v", s.log)
}

func countOf(log []string, entry string) int {
	n := 0
	for _, l := range log {
		if l == entry {
			n++
		}
	}
	return n
}
