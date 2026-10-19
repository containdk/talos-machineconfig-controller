package fake

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/neticdk/go-stdlib/assert"
	"github.com/neticdk/go-stdlib/require"

	"github.com/containdk/talos-machineconfig-controller/internal/talos"
)

const (
	n1 = "10.0.0.1"
	n2 = "10.0.0.2"
	n3 = "10.0.0.3"
)

var t0 = time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)

func newClient(t *testing.T, f *Fake) talos.Client {
	t.Helper()

	c, err := f.New(t.Context(), []byte("talosconfig"), "ctx")
	require.NoError(t, err)

	t.Cleanup(func() { _ = c.Close() })

	return c
}

func fixedClock(at time.Time) func() time.Time {
	return func() time.Time { return at }
}

func TestApply(t *testing.T) {
	tests := []struct {
		name          string
		mode          talos.ApplyMode
		dryRun        bool
		wantActive    string
		wantPersisted string
		wantMode      string
		wantErr       bool
	}{
		{name: "no reboot activates and persists", mode: talos.ApplyNoReboot, wantActive: "new", wantPersisted: "new", wantMode: "NoReboot"},
		{name: "staged persists only", mode: talos.ApplyStaged, wantActive: "old", wantPersisted: "new", wantMode: "Staged"},
		{name: "dry run changes nothing", mode: talos.ApplyNoReboot, dryRun: true, wantActive: "old", wantPersisted: "old", wantMode: "NoReboot"},
		{name: "unknown mode", mode: talos.ApplyMode("Reboot"), wantActive: "old", wantPersisted: "old", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := New()
			f.AddNode(n1, HealthyNode([]byte("old")))
			c := newClient(t, f)

			res, err := c.Apply(t.Context(), n1, []byte("new"), tt.mode, tt.dryRun)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				assert.Equal(t, res.Mode, tt.wantMode)
			}

			n, ok := f.Node(n1)
			require.True(t, ok)
			assert.Equal(t, string(n.Active), tt.wantActive)
			assert.Equal(t, string(n.Persisted), tt.wantPersisted)
		})
	}
}

func TestApplyNoRebootReplacesStaged(t *testing.T) {
	f := New()
	f.AddNode(n1, HealthyNode([]byte("a")))
	c := newClient(t, f)

	_, err := c.Apply(t.Context(), n1, []byte("b"), talos.ApplyStaged, false)
	require.NoError(t, err)
	_, err = c.Apply(t.Context(), n1, []byte("c"), talos.ApplyNoReboot, false)
	require.NoError(t, err)

	n, _ := f.Node(n1)
	assert.Equal(t, string(n.Active), "c")
	assert.Equal(t, string(n.Persisted), "c")
}

func TestPersistedConfig(t *testing.T) {
	f := New()
	f.AddNode(n1, HealthyNode([]byte("a")))
	f.AddNode(n2, Node{Active: []byte("maintenance")})
	c := newClient(t, f)

	got, err := c.PersistedConfig(t.Context(), n1)
	require.NoError(t, err)
	assert.Equal(t, string(got), "a")

	got[0] = 'x'
	n, _ := f.Node(n1)
	assert.Equal(t, string(n.Persisted), "a", "the returned slice is a copy")

	_, err = c.PersistedConfig(t.Context(), n2)
	assert.ErrorIs(t, err, talos.ErrNotPersisted)

	_, err = c.MachineConfig(t.Context(), n2)
	assert.NoError(t, err, "the active slot is independent of the persisted one")

	_, err = c.Apply(t.Context(), n2, []byte("b"), talos.ApplyStaged, false)
	require.NoError(t, err)
	got, err = c.PersistedConfig(t.Context(), n2)
	require.NoError(t, err)
	assert.Equal(t, string(got), "b")

	_, err = c.PersistedConfig(t.Context(), n3)
	assert.ErrorIs(t, err, talos.ErrUnreachable)

	assert.Len(t, f.OpsFor(MethodPersistedConfig), 3)
}

func TestDryRunResult(t *testing.T) {
	f := New()
	n := HealthyNode([]byte("a"))
	n.DryRunResult = talos.ApplyResult{Mode: "Staged", ModeDetails: "needs a reboot", Warnings: []string{"w"}}
	f.AddNode(n1, n)
	c := newClient(t, f)

	res, err := c.Apply(t.Context(), n1, []byte("b"), talos.ApplyNoReboot, true)
	require.NoError(t, err)
	assert.Equal(t, res, n.DryRunResult)

	res.Warnings[0] = "changed"
	got, _ := f.Node(n1)
	assert.Equal(t, got.DryRunResult.Warnings, []string{"w"})

	ops := f.OpsFor(MethodApply)
	require.Len(t, ops, 1)
	assert.True(t, ops[0].DryRun)
	assert.Equal(t, string(ops[0].Config), "b")

	errDry := errors.New("rejected")
	f.SetError(MethodApply, n1, errDry)
	_, err = c.Apply(t.Context(), n1, []byte("b"), talos.ApplyNoReboot, true)
	assert.ErrorIs(t, err, errDry)
}

func TestApplyTry(t *testing.T) {
	tests := []struct {
		name        string
		timeout     time.Duration
		inject      error
		wantErr     error
		wantLocal   bool
		wantActive  string
		wantTry     bool
		wantOps     int
		wantTimeout time.Duration
	}{
		{name: "activates without persisting", timeout: time.Minute, wantActive: "new", wantTry: true, wantOps: 1},
		{name: "zero timeout", timeout: 0, wantLocal: true, wantActive: "old"},
		{name: "negative timeout", timeout: -time.Second, wantLocal: true, wantActive: "old"},
		{name: "injected error", timeout: time.Minute, inject: errors.New("boom"), wantActive: "old", wantOps: 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := New()
			f.SetClock(fixedClock(t0))
			f.AddNode(n1, HealthyNode([]byte("old")))
			f.SetError(MethodApplyTry, n1, tt.inject)
			c := newClient(t, f)

			res, err := c.ApplyTry(t.Context(), n1, []byte("new"), tt.timeout)

			switch {
			case tt.wantLocal:
				require.Error(t, err)
				assert.Contains(t, err.Error(), "timeout")
			case tt.inject != nil:
				assert.ErrorIs(t, err, tt.inject)
			default:
				require.NoError(t, err)
				assert.Equal(t, res.Mode, "TRY")
			}

			n, _ := f.Node(n1)
			assert.Equal(t, string(n.Active), tt.wantActive)
			assert.Equal(t, string(n.Persisted), "old", "a try never persists")
			assert.Len(t, f.OpsFor(MethodApplyTry), tt.wantOps)

			if !tt.wantTry {
				assert.True(t, n.TryDeadline.IsZero())
				assert.Nil(t, n.TriedConfig)

				return
			}

			assert.Equal(t, n.TryDeadline, t0.Add(tt.timeout))
			assert.Equal(t, string(n.TriedConfig), "new")
			assert.Equal(t, string(n.RevertConfig), "old")
			assert.Equal(t, f.OpsFor(MethodApplyTry)[0].Timeout, tt.timeout)
		})
	}
}

func TestApplyTryDuringTry(t *testing.T) {
	f := New()
	f.SetClock(fixedClock(t0))
	f.AddNode(n1, HealthyNode([]byte("a")))
	c := newClient(t, f)

	_, err := c.ApplyTry(t.Context(), n1, []byte("b"), time.Minute)
	require.NoError(t, err)

	f.SetClock(fixedClock(t0.Add(30 * time.Second)))
	_, err = c.ApplyTry(t.Context(), n1, []byte("c"), time.Minute)
	require.NoError(t, err)

	n, _ := f.Node(n1)
	assert.Equal(t, string(n.Active), "c")
	assert.Equal(t, string(n.TriedConfig), "c")
	assert.Equal(t, string(n.RevertConfig), "b", "the revert target is what was active when the try was issued")
	assert.Equal(t, n.TryDeadline, t0.Add(90*time.Second))

	require.NoError(t, f.RevertTry(n1))
	n, _ = f.Node(n1)
	assert.Equal(t, string(n.Active), "b")
	assert.Equal(t, string(n.Persisted), "a")
	assert.True(t, n.TryDeadline.IsZero())
}

func TestTryAfterStagedRevertsToActive(t *testing.T) {
	f := New()
	f.AddNode(n1, HealthyNode([]byte("a")))
	c := newClient(t, f)

	_, err := c.Apply(t.Context(), n1, []byte("b"), talos.ApplyStaged, false)
	require.NoError(t, err)
	_, err = c.ApplyTry(t.Context(), n1, []byte("c"), time.Minute)
	require.NoError(t, err)

	require.NoError(t, f.RevertTry(n1))
	n, _ := f.Node(n1)
	assert.Equal(t, string(n.Active), "a", "a try reverts to the active slot, not the persisted one")
	assert.Equal(t, string(n.Persisted), "b")
}

func TestTryEnds(t *testing.T) {
	tests := []struct {
		name          string
		end           func(t *testing.T, f *Fake, c talos.Client)
		wantActive    string
		wantPersisted string
		wantTry       bool
	}{
		{
			name: "no reboot commits",
			end: func(t *testing.T, _ *Fake, c talos.Client) {
				_, err := c.Apply(t.Context(), n1, []byte("b"), talos.ApplyNoReboot, false)
				require.NoError(t, err)
			},
			wantActive: "b", wantPersisted: "b",
		},
		{
			name: "staged cancels the timer but leaves the try active",
			end: func(t *testing.T, _ *Fake, c talos.Client) {
				_, err := c.Apply(t.Context(), n1, []byte("c"), talos.ApplyStaged, false)
				require.NoError(t, err)
			},
			wantActive: "b", wantPersisted: "c",
		},
		{
			name: "dry run does not disturb the try",
			end: func(t *testing.T, _ *Fake, c talos.Client) {
				_, err := c.Apply(t.Context(), n1, []byte("c"), talos.ApplyNoReboot, true)
				require.NoError(t, err)
			},
			wantActive: "b", wantPersisted: "a", wantTry: true,
		},
		{
			name: "reboot boots the persisted configuration",
			end: func(t *testing.T, f *Fake, c talos.Client) {
				require.NoError(t, c.Reboot(t.Context(), n1))
				require.NoError(t, f.CompleteReboot(n1))
			},
			wantActive: "a", wantPersisted: "a",
		},
		{
			name: "revert",
			end: func(t *testing.T, f *Fake, _ talos.Client) {
				require.NoError(t, f.RevertTry(n1))
			},
			wantActive: "a", wantPersisted: "a",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := New()
			f.AddNode(n1, HealthyNode([]byte("a")))
			c := newClient(t, f)

			_, err := c.ApplyTry(t.Context(), n1, []byte("b"), time.Minute)
			require.NoError(t, err)

			tt.end(t, f, c)

			n, _ := f.Node(n1)
			assert.Equal(t, string(n.Active), tt.wantActive)
			assert.Equal(t, string(n.Persisted), tt.wantPersisted)
			assert.Equal(t, !n.TryDeadline.IsZero(), tt.wantTry)

			if !tt.wantTry {
				assert.Nil(t, n.TriedConfig)
				assert.Nil(t, n.RevertConfig)
				assert.Error(t, f.RevertTry(n1))
			}
		})
	}
}

func TestRevertTryErrors(t *testing.T) {
	f := New()
	f.AddNode(n1, HealthyNode([]byte("a")))

	assert.Error(t, f.RevertTry(n1), "no try active")
	assert.Error(t, f.RevertTry(n2), "unknown node")
}

func TestExpireTries(t *testing.T) {
	f := New()
	f.SetClock(fixedClock(t0))

	for _, a := range []string{n1, n2, n3} {
		f.AddNode(a, HealthyNode([]byte("a")))
	}

	c := newClient(t, f)

	_, err := c.ApplyTry(t.Context(), n1, []byte("b"), time.Minute)
	require.NoError(t, err)
	_, err = c.ApplyTry(t.Context(), n2, []byte("b"), 2*time.Minute)
	require.NoError(t, err)

	assert.Empty(t, f.ExpireTries(t0.Add(59*time.Second)))
	assert.Equal(t, f.ExpireTries(t0.Add(time.Minute)), []string{n1}, "a deadline that has arrived expires")

	n, _ := f.Node(n1)
	assert.Equal(t, string(n.Active), "a")
	n, _ = f.Node(n2)
	assert.Equal(t, string(n.Active), "b")

	assert.Equal(t, f.ExpireTries(t0.Add(time.Hour)), []string{n2})
	assert.Empty(t, f.ExpireTries(t0.Add(time.Hour)))

	n, _ = f.Node(n3)
	assert.Equal(t, string(n.Active), "a")
}

func TestSetClockDefault(t *testing.T) {
	f := New()
	f.SetClock(nil)
	f.AddNode(n1, HealthyNode([]byte("a")))
	c := newClient(t, f)

	before := time.Now()
	_, err := c.ApplyTry(t.Context(), n1, []byte("b"), time.Minute)
	require.NoError(t, err)

	n, _ := f.Node(n1)
	assert.False(t, n.TryDeadline.Before(before.Add(time.Minute)))
}

func TestRebootCycle(t *testing.T) {
	tests := []struct {
		name        string
		autoRecover bool
		staged      []byte
		wantActive  string
	}{
		{name: "manual without staged", wantActive: "a"},
		{name: "manual with staged", staged: []byte("b"), wantActive: "b"},
		{name: "auto recover with staged", autoRecover: true, staged: []byte("b"), wantActive: "b"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := New()
			f.SetAutoRecover(tt.autoRecover)
			f.AddNode(n1, HealthyNode([]byte("a")))
			c := newClient(t, f)

			if tt.staged != nil {
				_, err := c.Apply(t.Context(), n1, tt.staged, talos.ApplyStaged, false)
				require.NoError(t, err)
			}

			before, err := c.BootID(t.Context(), n1)
			require.NoError(t, err)
			assert.NotEmpty(t, before)

			require.NoError(t, c.Reboot(t.Context(), n1))

			if !tt.autoRecover {
				_, err = c.BootID(t.Context(), n1)
				require.ErrorIs(t, err, talos.ErrUnreachable)

				_, err = c.Health(t.Context(), n1)
				require.ErrorIs(t, err, talos.ErrUnreachable)

				n, _ := f.Node(n1)
				assert.True(t, n.Rebooting)
				assert.Equal(t, string(n.Active), "a")

				require.NoError(t, f.CompleteReboot(n1))
			}

			after, err := c.BootID(t.Context(), n1)
			require.NoError(t, err)
			assert.NotEqual(t, after, before)

			cfg, err := c.MachineConfig(t.Context(), n1)
			require.NoError(t, err)
			assert.Equal(t, string(cfg), tt.wantActive)

			n, _ := f.Node(n1)
			assert.False(t, n.Rebooting)
			assert.Equal(t, string(n.Persisted), tt.wantActive, "the persisted slot survives a reboot")
		})
	}
}

func TestCompleteRebootErrors(t *testing.T) {
	f := New()
	f.AddNode(n1, HealthyNode(nil))

	assert.Error(t, f.CompleteReboot(n1))
	assert.Error(t, f.CompleteReboot(n2))
}

func TestReachability(t *testing.T) {
	f := New()
	f.AddNode(n1, HealthyNode([]byte("a")))
	c := newClient(t, f)

	_, err := c.MachineConfig(t.Context(), n2)
	assert.ErrorIs(t, err, talos.ErrUnreachable)

	f.SetReachable(n1, false)
	_, err = c.MachineConfig(t.Context(), n1)
	assert.ErrorIs(t, err, talos.ErrUnreachable)

	f.SetReachable(n1, true)
	_, err = c.MachineConfig(t.Context(), n1)
	assert.NoError(t, err)

	f.RemoveNode(n1)
	_, err = c.MachineConfig(t.Context(), n1)
	assert.ErrorIs(t, err, talos.ErrUnreachable)

	assert.Empty(t, f.OpsFor(MethodMachineConfig)[1:], "unreachable calls are not logged")
}

func TestInjectedErrors(t *testing.T) {
	errNode := errors.New("node error")
	errAll := errors.New("global error")

	f := New()
	f.AddNode(n1, HealthyNode([]byte("a")))
	f.AddNode(n2, HealthyNode([]byte("a")))
	c := newClient(t, f)

	f.SetError(MethodApply, "", errAll)
	f.SetError(MethodApply, n1, errNode)

	tests := []struct {
		node string
		want error
	}{
		{node: n1, want: errNode},
		{node: n2, want: errAll},
		{node: n3, want: errAll},
	}

	for _, tt := range tests {
		t.Run(tt.node, func(t *testing.T) {
			_, err := c.Apply(t.Context(), tt.node, []byte("b"), talos.ApplyNoReboot, false)
			assert.ErrorIs(t, err, tt.want)
		})
	}

	n, _ := f.Node(n1)
	assert.Equal(t, string(n.Active), "a", "a failed apply changes nothing")

	ops := f.OpsFor(MethodApply)
	require.Len(t, ops, 3)
	assert.ErrorIs(t, ops[0].Err, errNode)

	_, err := c.BootID(t.Context(), n1)
	assert.NoError(t, err, "injection is per method")

	_, err = c.ApplyTry(t.Context(), n1, []byte("b"), time.Minute)
	assert.NoError(t, err, "ApplyTry is a method of its own")

	f.SetError(MethodApply, n1, nil)
	f.SetError(MethodApply, "", nil)

	_, err = c.Apply(t.Context(), n1, []byte("b"), talos.ApplyNoReboot, false)
	assert.NoError(t, err)
}

func TestFactoryNew(t *testing.T) {
	f := New()
	errNew := errors.New("bad talosconfig")

	f.SetError(MethodNew, "ignored", errNew)
	_, err := f.New(t.Context(), []byte("cfg"), "a")
	assert.ErrorIs(t, err, errNew)
	assert.Equal(t, f.OpenClients(), 0)

	f.SetError(MethodNew, "", nil)
	c, err := f.New(t.Context(), []byte("cfg"), "b")
	require.NoError(t, err)
	assert.Equal(t, f.OpenClients(), 1)

	assert.Equal(t, f.NewCalls(), []NewCall{
		{Talosconfig: []byte("cfg"), ContextName: "a"},
		{Talosconfig: []byte("cfg"), ContextName: "b"},
	})

	require.NoError(t, c.Close())
	require.NoError(t, c.Close())
	assert.Equal(t, f.OpenClients(), 0)

	f.AddNode(n1, HealthyNode(nil))
	_, err = c.BootID(t.Context(), n1)
	assert.ErrorIs(t, err, errClosed)
}

func TestHealthIsolation(t *testing.T) {
	f := New()
	n := HealthyNode(nil)
	n.Health.UnhealthyServices = []string{"kubelet"}
	f.AddNode(n1, n)
	c := newClient(t, f)

	h, err := c.Health(t.Context(), n1)
	require.NoError(t, err)
	assert.Equal(t, h, talos.NodeHealth{Stage: "running", Ready: true, UnhealthyServices: []string{"kubelet"}})

	h.UnhealthyServices[0] = "changed"
	n.Health.UnhealthyServices[0] = "changed"

	got, _ := f.Node(n1)
	assert.Equal(t, got.Health.UnhealthyServices, []string{"kubelet"})

	f.UpdateNode(n1, func(n *Node) { n.Health = talos.NodeHealth{Stage: "booting"} })
	h, err = c.Health(t.Context(), n1)
	require.NoError(t, err)
	assert.Equal(t, h.Stage, "booting")
	assert.False(t, h.Ready)
	assert.False(t, f.UpdateNode(n3, func(*Node) {}))
}

func TestEtcd(t *testing.T) {
	f := New()

	for i, addr := range []string{n1, n2} {
		n := HealthyNode(nil)
		n.EtcdMember = true
		n.EtcdHealthy = true
		n.Hostname = fmt.Sprintf("cp%d", i+1)
		n.MemberID = uint64(20 - i)
		f.AddNode(addr, n)
	}

	f.AddNode(n3, HealthyNode(nil))
	f.UpdateNode(n2, func(n *Node) { n.EtcdHealthy = false; n.Unreachable = true; n.Learner = true })

	c := newClient(t, f)

	members, err := c.EtcdMembers(t.Context(), n1)
	require.NoError(t, err)
	assert.Equal(t, members, []talos.EtcdMember{{ID: 19, Hostname: "cp2", Learner: true}, {ID: 20, Hostname: "cp1"}})

	healthy, err := c.EtcdHealthy(t.Context(), n1)
	require.NoError(t, err)
	assert.True(t, healthy)

	f.UpdateNode(n1, func(n *Node) { n.EtcdAlarm = true })
	healthy, err = c.EtcdHealthy(t.Context(), n1)
	require.NoError(t, err)
	assert.False(t, healthy, "an alarm makes a member unhealthy")

	_, err = c.EtcdHealthy(t.Context(), n2)
	assert.ErrorIs(t, err, talos.ErrUnreachable)

	f.SetReachable(n2, true)
	healthy, err = c.EtcdHealthy(t.Context(), n2)
	require.NoError(t, err)
	assert.False(t, healthy)

	_, err = c.EtcdMembers(t.Context(), n3)
	assert.Error(t, err)
	_, err = c.EtcdHealthy(t.Context(), n3)
	assert.Error(t, err)
}

func TestEtcdForfeitLeadership(t *testing.T) {
	f := New()
	cp := HealthyNode(nil)
	cp.EtcdMember = true
	f.AddNode(n1, cp)
	f.AddNode(n2, HealthyNode(nil))
	c := newClient(t, f)

	require.NoError(t, c.EtcdForfeitLeadership(t.Context(), n1))
	require.NoError(t, c.EtcdForfeitLeadership(t.Context(), n1), "a member that does not lead answers without error")

	n, _ := f.Node(n1)
	assert.Equal(t, n.Forfeits, 2)

	assert.Error(t, c.EtcdForfeitLeadership(t.Context(), n2), "a worker has no member")
	assert.ErrorIs(t, c.EtcdForfeitLeadership(t.Context(), n3), talos.ErrUnreachable)

	errForfeit := errors.New("forfeit failed")
	f.SetError(MethodEtcdForfeitLeadership, n1, errForfeit)
	assert.ErrorIs(t, c.EtcdForfeitLeadership(t.Context(), n1), errForfeit)

	n, _ = f.Node(n1)
	assert.Equal(t, n.Forfeits, 2, "an injected error is not counted")

	ops := f.OpsFor(MethodEtcdForfeitLeadership)
	require.Len(t, ops, 4)
	assert.Equal(t, ops[0], Op{Method: MethodEtcdForfeitLeadership, Node: n1})
	assert.Equal(t, ops[3].Err, errForfeit)
}

func TestVersion(t *testing.T) {
	f := New()
	n := HealthyNode(nil)
	n.Version = "v1.14.1"
	f.AddNode(n1, n)
	f.AddNode(n2, HealthyNode(nil))
	c := newClient(t, f)

	v, err := c.Version(t.Context(), n1)
	require.NoError(t, err)
	assert.Equal(t, v, "v1.14.1")

	v, err = c.Version(t.Context(), n2)
	require.NoError(t, err)
	assert.Empty(t, v, "a node without a version reports none")

	f.UpdateNode(n1, func(n *Node) { n.Version = "v1.14.2" })
	v, err = c.Version(t.Context(), n1)
	require.NoError(t, err)
	assert.Equal(t, v, "v1.14.2")

	_, err = c.Version(t.Context(), n3)
	assert.ErrorIs(t, err, talos.ErrUnreachable)

	errVersion := errors.New("version failed")
	f.SetError(MethodVersion, "", errVersion)
	_, err = c.Version(t.Context(), n1)
	assert.ErrorIs(t, err, errVersion)

	assert.Len(t, f.OpsFor(MethodVersion), 4)
}

func TestCanceledContext(t *testing.T) {
	f := New()
	f.AddNode(n1, HealthyNode(nil))
	c := newClient(t, f)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := c.BootID(ctx, n1)
	assert.ErrorIs(t, err, context.Canceled)
}

func TestOpsLog(t *testing.T) {
	f := New()
	f.AddNode(n1, HealthyNode(nil))
	c := newClient(t, f)

	_, _ = c.MachineConfig(t.Context(), n1)
	_, _ = c.ApplyTry(t.Context(), n1, []byte("b"), time.Minute)
	_ = c.Reboot(t.Context(), n1)

	ops := f.Ops()
	require.Len(t, ops, 4)
	assert.Equal(t, ops[0].Method, MethodNew)
	assert.Equal(t, ops[1], Op{Method: MethodMachineConfig, Node: n1})
	assert.Equal(t, ops[2], Op{Method: MethodApplyTry, Node: n1, Config: []byte("b"), Timeout: time.Minute})
	assert.Equal(t, ops[3], Op{Method: MethodReboot, Node: n1})

	f.ResetOps()
	assert.Empty(t, f.Ops())
}

func TestConcurrentUse(t *testing.T) {
	f := New()
	f.SetAutoRecover(true)

	addrs := []string{n1, n2, n3}
	for _, a := range addrs {
		f.AddNode(a, HealthyNode([]byte("a")))
	}

	c := newClient(t, f)

	var wg sync.WaitGroup

	for i := range 30 {
		addr := addrs[i%len(addrs)]

		wg.Go(func() {
			_, _ = c.ApplyTry(t.Context(), addr, []byte("try"), time.Minute)
			_, _ = c.Apply(t.Context(), addr, []byte("b"), talos.ApplyStaged, false)
			_ = c.Reboot(t.Context(), addr)
			_, _ = c.BootID(t.Context(), addr)
			_, _ = c.Health(t.Context(), addr)
			_, _ = c.PersistedConfig(t.Context(), addr)
			_ = f.ExpireTries(time.Now().Add(time.Hour))
			f.SetReachable(addr, true)
			_ = f.Ops()
		})
	}

	wg.Wait()

	for _, a := range addrs {
		n, _ := f.Node(a)
		assert.Equal(t, string(n.Persisted), "b")
		assert.True(t, string(n.Active) == "b" || string(n.Active) == "try")
	}
}
