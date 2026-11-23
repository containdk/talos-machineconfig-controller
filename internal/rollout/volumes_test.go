package rollout

import (
	"testing"
	"time"

	"github.com/neticdk/go-stdlib/assert"
)

func TestStagingWaitsForVolumesToDetach(t *testing.T) {
	in := disruptiveInput()
	d := startNode(t, &in) // cordon and drain
	in.Status = d.Status

	in.Now = in.Now.Add(10 * time.Second)
	obs(&in, "w1", func(o *Observation) {
		o.Unschedulable = true
		o.DrainAttachedVolumes = []string{"pv-data"}
	})
	d = Decide(in)
	assert.Equal(t, d.Actions, acts(act(ActionDrainStep, "w1")))
	assert.Contains(t, node(t, d, "w1").Message, "waiting for volumes to detach: pv-data")

	in.Status = d.Status
	in.Now = in.Now.Add(10 * time.Second)
	obs(&in, "w1", func(o *Observation) { o.DrainAttachedVolumes, o.DrainDone = nil, true })
	d = Decide(in)
	assert.Equal(t, d.Actions, acts(act(ActionApplyStaged, "w1")))

	in.Status = d.Status
	in.Now = in.Now.Add(10 * time.Second)
	in.Nodes["w1"] = staged(in.Nodes["w1"])
	d = Decide(in)
	assert.Equal(t, d.Actions, acts(act(ActionReboot, "w1")))
}
