package controller

import (
	"testing"

	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
)

func TestHeldNodes(t *testing.T) {
	set := &v1alpha1.MachineConfigSet{
		ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
			v1alpha1.AnnotationHoldNodes: " w2, ,w3,w1",
		}},
		Spec: v1alpha1.MachineConfigSetSpec{Rollout: v1alpha1.RolloutPolicy{HeldNodes: []string{"w1"}}},
	}

	assert.Equal(t, map[string]string{
		"w1": "spec.rollout.heldNodes",
		"w2": "the talos.netic.dk/hold-nodes annotation",
		"w3": "the talos.netic.dk/hold-nodes annotation",
	}, heldNodes(set))
	assert.Empty(t, heldNodes(&v1alpha1.MachineConfigSet{}))
}

func TestHoldPassedToDecide(t *testing.T) {
	f := newFixture(t)
	f.updateSet(func(s *v1alpha1.MachineConfigSet) {
		s.Spec.Rollout.HeldNodes = []string{"w1"}
		s.Annotations = map[string]string{v1alpha1.AnnotationHoldNodes: "cp1"}
	})

	f.mustReconcile()

	assert.Equal(t, map[string]string{
		"w1":  "spec.rollout.heldNodes",
		"cp1": "the talos.netic.dk/hold-nodes annotation",
	}, f.decide.last().Held)
}
