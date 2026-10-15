package fake

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/neticdk/go-stdlib/assert"
	"github.com/neticdk/go-stdlib/require"

	"github.com/containdk/talos-machineconfig-controller/internal/talos"
)

const (
	n1 = "10.0.0.1"
	n2 = "10.0.0.2"
	n3 = "10.0.0.3"
)

func newClient(t *testing.T, f *Fake) talos.Client {
	t.Helper()

	c, err := f.New(t.Context(), []byte("talosconfig"), "ctx")
	require.NoError(t, err)

	t.Cleanup(func() { _ = c.Close() })

	return c
}

func TestApply(t *testing.T) {
	tests := []struct {
		name       string
		mode       talos.ApplyMode
		dryRun     bool
		wantActive string
		wantStaged string
		wantMode   string
		wantErr    bool
	}{
		{name: "no reboot activates", mode: talos.ApplyNoReboot, wantActive: "new", wantMode: "NoReboot"},
		{name: "staged stages", mode: talos.ApplyStaged, wantActive: "old", wantStaged: "new", wantMode: "Staged"},
		{name: "dry run changes nothing", mode: talos.ApplyNoReboot, dryRun: true, wantActive: "old", wantMode: "NoReboot"},
		{name: "unknown mode", mode: talos.ApplyMode("Reboot"), wantActive: "old", wantErr: true},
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
			assert.Equal(t, string(n.Staged), tt.wantStaged)
		})
	}
}

func TestApplyNoRebootDropsStaged(t *testing.T) {
	f := New()
	f.AddNode(n1, HealthyNode([]byte("a")))
	c := newClient(t, f)

	_, err := c.Apply(t.Context(), n1, []byte("b"), talos.ApplyStaged, false)
	require.NoError(t, err)
	_, err = c.Apply(t.Context(), n1, []byte("c"), talos.ApplyNoReboot, false)
	require.NoError(t, err)

	n, _ := f.Node(n1)
	assert.Equal(t, string(n.Active), "c")
	assert.Nil(t, n.Staged)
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
			assert.Nil(t, n.Staged)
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
	f.UpdateNode(n2, func(n *Node) { n.EtcdHealthy = false; n.Unreachable = true })

	c := newClient(t, f)

	members, err := c.EtcdMembers(t.Context(), n1)
	require.NoError(t, err)
	assert.Equal(t, members, []talos.EtcdMember{{ID: 19, Hostname: "cp2"}, {ID: 20, Hostname: "cp1"}})

	healthy, err := c.EtcdHealthy(t.Context(), n1)
	require.NoError(t, err)
	assert.True(t, healthy)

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
	_ = c.Reboot(t.Context(), n1)

	ops := f.Ops()
	require.Len(t, ops, 3)
	assert.Equal(t, ops[0].Method, MethodNew)
	assert.Equal(t, ops[1], Op{Method: MethodMachineConfig, Node: n1})
	assert.Equal(t, ops[2], Op{Method: MethodReboot, Node: n1})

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
			_, _ = c.Apply(t.Context(), addr, []byte("b"), talos.ApplyStaged, false)
			_ = c.Reboot(t.Context(), addr)
			_, _ = c.BootID(t.Context(), addr)
			_, _ = c.Health(t.Context(), addr)
			f.SetReachable(addr, true)
			_ = f.Ops()
		})
	}

	wg.Wait()

	for _, a := range addrs {
		n, _ := f.Node(a)
		assert.Equal(t, string(n.Active), "b")
	}
}
