package fake

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/neticdk/go-stdlib/assert"
	"github.com/neticdk/go-stdlib/require"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
	"github.com/containdk/talos-machineconfig-controller/internal/kubernetes"
)

func TestClusterNodes(t *testing.T) {
	ctx := context.Background()
	c := NewCluster()
	c.SetNode("a", kubernetes.NodeState{Ready: true})
	c.SetNode("b", kubernetes.NodeState{Ready: false, Problems: []string{"MemoryPressure"}})

	s, err := c.Node(ctx, "b")
	require.NoError(t, err)
	assert.Equal(t, s, kubernetes.NodeState{Exists: true, Problems: []string{"MemoryPressure"}})

	s, err = c.Node(ctx, "missing")
	require.NoError(t, err)
	assert.False(t, s.Exists)

	already, err := c.Cordon(ctx, "a")
	require.NoError(t, err)
	assert.False(t, already)
	already, err = c.Cordon(ctx, "a")
	require.NoError(t, err)
	assert.True(t, already)

	un, err := c.UnavailableNodes(ctx)
	require.NoError(t, err)
	assert.Equal(t, un, []string{"a", "b"})

	require.NoError(t, c.Uncordon(ctx, "a"))
	assert.False(t, c.NodeState("a").Unschedulable)

	_, err = c.Cordon(ctx, "missing")
	assert.Error(t, err)
}

func TestClusterDrain(t *testing.T) {
	ctx := context.Background()
	c := NewCluster()
	c.SetPods("n", "p1", "p2")
	c.SetBlocked("n", "ns/pdb: disruption budget")

	tests := []struct {
		name  string
		setup func()
		want  kubernetes.DrainResult
	}{
		{
			name: "blocked holds the queue",
			want: kubernetes.DrainResult{Remaining: 3, BlockedBy: []string{"ns/pdb: disruption budget"}},
		},
		{
			name:  "unblocked advances one pod",
			setup: func() { c.SetBlocked("n"); c.SetMigrating("n", "ns/vl: migrating") },
			want:  kubernetes.DrainResult{Remaining: 2, Migrating: []string{"ns/vl: migrating"}},
		},
		{
			name:  "migration ends",
			setup: func() { c.SetMigrating("n") },
			want:  kubernetes.DrainResult{Remaining: 0, Done: true},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.setup != nil {
				tt.setup()
			}
			got, err := c.DrainStep(ctx, "n")
			require.NoError(t, err)
			assert.Equal(t, got, tt.want)
		})
	}
	assert.Equal(t, c.CallCount(MethodDrainStep), 3)
}

func TestClusterAPIServer(t *testing.T) {
	ctx := context.Background()
	c := NewCluster()
	c.SetNode("cp", kubernetes.NodeState{Ready: true})
	boom := errors.New("boom")

	tests := []struct {
		name    string
		setup   func()
		node    string
		want    kubernetes.APIServerState
		wantErr error
	}{
		{name: "unset node is not ready", node: "cp"},
		{name: "set ready", setup: func() { c.SetAPIServerReady("cp", true) }, node: "cp", want: kubernetes.APIServerState{Ready: true}},
		{
			name:  "version is kept beside readiness",
			setup: func() { c.SetAPIServerVersion("cp", "v1.35.1") },
			node:  "cp",
			want:  kubernetes.APIServerState{Ready: true, Version: "v1.35.1"},
		},
		{name: "other node stays unset", node: "worker"},
		{
			name:  "set not ready",
			setup: func() { c.SetAPIServerReady("cp", false) },
			node:  "cp",
			want:  kubernetes.APIServerState{Version: "v1.35.1"},
		},
		{name: "injected error", setup: func() { c.SetError(MethodAPIServer, boom) }, node: "cp", wantErr: boom},
		{
			name:  "error cleared",
			setup: func() { c.SetError(MethodAPIServer, nil); c.SetAPIServerReady("cp", true) },
			node:  "cp",
			want:  kubernetes.APIServerState{Ready: true, Version: "v1.35.1"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.setup != nil {
				tt.setup()
			}
			got, err := c.APIServer(ctx, tt.node)
			if tt.wantErr != nil {
				assert.ErrorIs(t, err, tt.wantErr)
				assert.Equal(t, got, kubernetes.APIServerState{})
				return
			}
			require.NoError(t, err)
			assert.Equal(t, got, tt.want)
		})
	}

	assert.Equal(t, c.CallCount(MethodAPIServer), len(tests))
	assert.Equal(t, c.Calls()[len(tests)-1], Call{Method: MethodAPIServer, Node: "cp"})
	assert.Equal(t, c.CallCount(MethodNode), 0)
}

func TestClusterErrorsAndChecks(t *testing.T) {
	ctx := context.Background()
	c := NewCluster()
	boom := errors.New("boom")
	c.SetError(MethodDrainStep, boom)
	_, err := c.DrainStep(ctx, "n")
	assert.ErrorIs(t, err, boom)
	c.SetError(MethodDrainStep, nil)
	_, err = c.DrainStep(ctx, "n")
	assert.NoError(t, err)

	checks := []v1alpha1.HealthCheck{{Kind: "Deployment", Name: "web", Expr: "true"}}
	got, err := c.RunChecks(ctx, checks)
	require.NoError(t, err)
	assert.Equal(t, got, []kubernetes.CheckResult{{Check: "Deployment/web", Passed: true}})

	c.SetCheckResult(false, "not ready")
	got, err = c.RunChecks(ctx, checks)
	require.NoError(t, err)
	assert.Equal(t, got, []kubernetes.CheckResult{{Check: "Deployment/web", Message: "not ready"}})

	assert.Equal(t, c.Calls(), []Call{
		{Method: MethodDrainStep, Node: "n"},
		{Method: MethodDrainStep, Node: "n"},
		{Method: MethodRunChecks},
		{Method: MethodRunChecks},
	})
}

func TestFactory(t *testing.T) {
	ctx := context.Background()
	def, other := NewCluster(), NewCluster()
	f := NewFactory(def)
	f.Set([]byte("kc"), other)

	got, err := f.New(ctx, nil)
	require.NoError(t, err)
	assert.True(t, got == kubernetes.Cluster(def))

	got, err = f.New(ctx, []byte("kc"))
	require.NoError(t, err)
	assert.True(t, got == kubernetes.Cluster(other))

	f.SetError(errors.New("bad kubeconfig"))
	_, err = f.New(ctx, nil)
	assert.Error(t, err)

	_, err = NewFactory(nil).New(ctx, []byte("x"))
	assert.Error(t, err)

	assert.Equal(t, f.Requests(), [][]byte{nil, []byte("kc"), nil})
}

func TestClusterConcurrent(t *testing.T) {
	ctx := context.Background()
	c := NewCluster()
	c.SetNode("n", kubernetes.NodeState{Ready: true})
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			_, _ = c.Cordon(ctx, "n")
			_, _ = c.DrainStep(ctx, "n")
			_, _ = c.Node(ctx, "n")
			_ = c.Uncordon(ctx, "n")
		})
	}
	wg.Wait()
	assert.Len(t, c.Calls(), 32)
}
