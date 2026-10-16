package rollout

import (
	"testing"
	"time"

	"github.com/neticdk/go-stdlib/assert"
)

func TestRebootWaitsForVolumesToDetach(t *testing.T) {
	in := disruptiveInput()
	d := decideTwice(t, in) // cordon and drain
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
	assert.Equal(t, d.Actions, acts(act(ActionApplyStaged, "w1"), act(ActionReboot, "w1")))
}
