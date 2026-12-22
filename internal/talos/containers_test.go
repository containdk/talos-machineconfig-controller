package talos

import (
	"context"
	"testing"

	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/resource/meta"
	"github.com/cosi-project/runtime/pkg/resource/typed"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/cosi-project/runtime/pkg/state/impl/namespaced"
	"github.com/siderolabs/talos/pkg/machinery/resources/containers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// statusSpec stands in for the ContainerStatus of Talos 1.15, which the
// library of Talos 1.14 does not have.
type statusSpec struct {
	Health     string   `yaml:"health"`
	WaitingFor []string `yaml:"waitingFor,omitempty"`
}

func (s statusSpec) DeepCopy() statusSpec { return s }

type statusExtension struct{}

func (statusExtension) ResourceDefinition() meta.ResourceDefinitionSpec {
	return meta.ResourceDefinitionSpec{Type: containerStatusType, DefaultNamespace: containers.NamespaceName}
}

func containerState(t *testing.T, defs ...meta.ResourceDefinitionSpec) state.State {
	t.Helper()

	st := state.WrapCore(namespaced.NewState(func(string) state.CoreState { return inmem.NewState() }))

	for _, d := range defs {
		rd, err := meta.NewResourceDefinition(d)
		require.NoError(t, err)
		require.NoError(t, st.Create(context.Background(), rd))
	}

	return st
}

func addSpec(t *testing.T, st state.State, id string, phase containers.ContainerImagePhase) {
	t.Helper()
	require.NoError(t, st.Create(t.Context(), containers.NewContainerSpec(containers.NamespaceName, id)))

	img := containers.NewContainerImageStatus(containers.NamespaceName, id)
	img.TypedSpec().Phase = phase
	require.NoError(t, st.Create(t.Context(), img))
}

func TestUnhealthyContainers(t *testing.T) {
	spec := containers.ContainerSpecExtension{}.ResourceDefinition()
	status := statusExtension{}.ResourceDefinition()

	t.Run("Talos without containers", func(t *testing.T) {
		got, err := unhealthyContainers(t.Context(), containerState(t))
		require.NoError(t, err)
		assert.Empty(t, got)
	})

	t.Run("Talos 1.14 without ContainerStatus", func(t *testing.T) {
		st := containerState(t, spec)

		for _, c := range []struct {
			id    string
			image containers.ContainerImagePhase
			phase []containers.ContainerInstancePhase
		}{
			{"ok", containers.ContainerImagePhaseReady, []containers.ContainerInstancePhase{containers.ContainerInstancePhaseFailed, containers.ContainerInstancePhaseRunning}},
			{"crashed", containers.ContainerImagePhaseReady, []containers.ContainerInstancePhase{containers.ContainerInstancePhaseRunning, containers.ContainerInstancePhaseTerminated}},
			// Talos keeps the old instance while it pulls the changed image.
			{"bad-image", containers.ContainerImagePhasePulling, []containers.ContainerInstancePhase{containers.ContainerInstancePhaseRunning}},
			{"not-started", containers.ContainerImagePhaseReady, nil},
		} {
			addSpec(t, st, c.id, c.image)

			for gen, phase := range c.phase {
				is := containers.NewContainerInstanceStatus(containers.NamespaceName, c.id+"-"+string(rune('0'+gen)))
				is.TypedSpec().ContainerID, is.TypedSpec().Generation, is.TypedSpec().Phase = c.id, uint64(gen), phase
				require.NoError(t, st.Create(t.Context(), is))
			}
		}

		got, err := unhealthyContainers(t.Context(), st)
		require.NoError(t, err)
		assert.Equal(t, []string{"bad-image", "crashed", "not-started"}, got)
	})

	t.Run("ContainerStatus decides from Talos 1.15", func(t *testing.T) {
		st := containerState(t, spec, status)

		for id, s := range map[string]statusSpec{
			"ok":       {Health: "healthy"},
			"degraded": {Health: "degraded"},
			"waiting":  {Health: "healthy", WaitingFor: []string{"container db"}},
		} {
			addSpec(t, st, id, containers.ContainerImagePhaseReady)

			cs := typed.NewResource[statusSpec, statusExtension](
				resource.NewMetadata(containers.NamespaceName, containerStatusType, id, resource.VersionUndefined), s)
			require.NoError(t, st.Create(t.Context(), cs))
		}

		addSpec(t, st, "no-status", containers.ContainerImagePhaseReady)

		got, err := unhealthyContainers(t.Context(), st)
		require.NoError(t, err)
		assert.Equal(t, []string{"degraded", "no-status", "waiting"}, got)
	})
}
