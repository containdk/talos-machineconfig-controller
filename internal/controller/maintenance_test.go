package controller

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestMaintenanceModeObserved(t *testing.T) {
	f := newFixture(t)
	f.talos.nodes[workerAddr].maintenance = true

	f.mustReconcile()

	w := f.decide.last().Nodes["w1"]
	assert.True(t, w.Maintenance)
	assert.False(t, w.TalosReachable, "nothing may be sent to a node in maintenance mode")
	cp := f.decide.last().Nodes["cp1"]
	assert.False(t, cp.Maintenance)
	assert.Equal(t, 1, f.talos.maintenanceProbes, "only a node whose configuration read failed is probed")
}

func TestRunningNodesAreNotProbed(t *testing.T) {
	f := newFixture(t)

	f.mustReconcile()

	assert.Zero(t, f.talos.maintenanceProbes)
	assert.False(t, f.decide.last().Nodes["w1"].Maintenance)
}

func TestUnreachableNodeIsNotProbed(t *testing.T) {
	f := newFixture(t)
	f.talos.nodes[workerAddr].unreachable = true

	f.mustReconcile()

	assert.Zero(t, f.talos.maintenanceProbes)
	assert.False(t, f.decide.last().Nodes["w1"].Maintenance)
}
