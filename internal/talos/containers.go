package talos

import (
	"context"
	"slices"
	"strings"

	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/resource/meta"
	"github.com/cosi-project/runtime/pkg/safe"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/siderolabs/talos/pkg/machinery/resources/containers"
)

// unhealthyContainers lists the declared containers that do not run as
// declared. Talos keeps the old instance running while it pulls a changed
// image, so the state of the instance alone would call a change healthy whose
// image does not exist; the image status is read too.
func unhealthyContainers(ctx context.Context, st state.State) ([]string, error) {
	// Talos before 1.14 has no containers, and 1.14 no ContainerStatus.
	if ok, err := registered(ctx, st, containers.ContainerSpecType); err != nil || !ok {
		return nil, err
	}

	specs, err := safe.StateListAll[*containers.ContainerSpec](ctx, st)
	if err != nil || specs.Len() == 0 {
		return nil, err
	}

	images, err := safe.StateListAll[*containers.ContainerImageStatus](ctx, st)
	if err != nil {
		return nil, err
	}

	pulled := map[string]bool{}
	for img := range images.All() {
		pulled[img.Metadata().ID()] = img.TypedSpec().Phase == containers.ContainerImagePhaseReady
	}

	running, err := healthyContainers(ctx, st)
	if err != nil {
		return nil, err
	}

	var out []string

	for spec := range specs.All() {
		if id := spec.Metadata().ID(); !pulled[id] || !running[id] {
			out = append(out, id)
		}
	}

	slices.Sort(out)

	return out, nil
}

func healthyContainers(ctx context.Context, st state.State) (map[string]bool, error) {
	out := map[string]bool{}

	hasStatus, err := registered(ctx, st, containers.ContainerStatusType)
	if err != nil {
		return nil, err
	}

	if hasStatus {
		statuses, err := safe.StateListAll[*containers.ContainerStatus](ctx, st)
		if err != nil {
			return nil, err
		}

		for s := range statuses.All() {
			// A container waiting for a dependency keeps the health of the
			// instance its new configuration is to replace.
			out[s.Metadata().ID()] = s.TypedSpec().Health == containers.ContainerHealthHealthy && len(s.TypedSpec().WaitingFor) == 0
		}

		return out, nil
	}

	instances, err := safe.StateListAll[*containers.ContainerInstanceStatus](ctx, st)
	if err != nil {
		return nil, err
	}

	newest := map[string]uint64{}

	for i := range instances.All() {
		s := i.TypedSpec()
		if g, seen := newest[s.ContainerID]; seen && g > s.Generation {
			continue
		}

		newest[s.ContainerID] = s.Generation
		out[s.ContainerID] = s.Phase == containers.ContainerInstancePhaseRunning
	}

	return out, nil
}

// registered reports whether the node knows a resource type. Listing one it
// does not know fails with the same code as a missing permission.
func registered(ctx context.Context, st state.State, t resource.Type) (bool, error) {
	_, err := safe.StateGetByID[*meta.ResourceDefinition](ctx, st, strings.ToLower(t))
	if state.IsNotFoundError(err) {
		return false, nil
	}

	return err == nil, err
}
