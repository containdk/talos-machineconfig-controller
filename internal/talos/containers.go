package talos

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/resource/meta"
	"github.com/cosi-project/runtime/pkg/safe"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/siderolabs/talos/pkg/machinery/resources/containers"
	"go.yaml.in/yaml/v4"
)

// containerStatusType is new in Talos 1.15. It is named here because the
// controller also reads it when built with the library of Talos 1.14.
const containerStatusType = resource.Type("ContainerStatuses.containers.talos.dev")

// containerFields are the fields read from the container resources. They are
// read as YAML: their Go types differ between Talos 1.14 and 1.15, and a node
// may run either.
type containerFields struct {
	id string

	Phase       string   `yaml:"phase"`
	ContainerID string   `yaml:"containerID"`
	Generation  uint64   `yaml:"generation"`
	Health      string   `yaml:"health"`
	WaitingFor  []string `yaml:"waitingFor"`
}

// unhealthyContainers lists the declared containers that do not run as
// declared. Talos keeps the old instance running while it pulls a changed
// image, so the state of the instance alone would call a change healthy whose
// image does not exist; the image status is read too.
func unhealthyContainers(ctx context.Context, st state.State) ([]string, error) {
	// Talos before 1.14 has no containers, and 1.14 no ContainerStatus.
	if ok, err := registered(ctx, st, containers.ContainerSpecType); err != nil || !ok {
		return nil, err
	}

	specs, err := listContainers(ctx, st, containers.ContainerSpecType)
	if err != nil || len(specs) == 0 {
		return nil, err
	}

	images, err := listContainers(ctx, st, containers.ContainerImageStatusType)
	if err != nil {
		return nil, err
	}

	pulled := map[string]bool{}
	for _, img := range images {
		pulled[img.id] = img.Phase == "ready"
	}

	running, err := healthyContainers(ctx, st)
	if err != nil {
		return nil, err
	}

	var out []string

	for _, spec := range specs {
		if !pulled[spec.id] || !running[spec.id] {
			out = append(out, spec.id)
		}
	}

	slices.Sort(out)

	return out, nil
}

func healthyContainers(ctx context.Context, st state.State) (map[string]bool, error) {
	out := map[string]bool{}

	hasStatus, err := registered(ctx, st, containerStatusType)
	if err != nil {
		return nil, err
	}

	if hasStatus {
		statuses, err := listContainers(ctx, st, containerStatusType)
		if err != nil {
			return nil, err
		}

		for _, s := range statuses {
			// A container waiting for a dependency keeps the health of the
			// instance its new configuration is to replace.
			out[s.id] = s.Health == "healthy" && len(s.WaitingFor) == 0
		}

		return out, nil
	}

	instances, err := listContainers(ctx, st, containers.ContainerInstanceStatusType)
	if err != nil {
		return nil, err
	}

	newest := map[string]uint64{}

	for _, s := range instances {
		if g, seen := newest[s.ContainerID]; seen && g > s.Generation {
			continue
		}

		newest[s.ContainerID] = s.Generation
		out[s.ContainerID] = s.Phase == "running"
	}

	return out, nil
}

func listContainers(ctx context.Context, st state.State, t resource.Type) ([]containerFields, error) {
	list, err := st.List(ctx, resource.NewMetadata(containers.NamespaceName, t, "", resource.VersionUndefined),
		state.WithListUnmarshalOptions(state.WithSkipProtobufUnmarshal()))
	if err != nil {
		return nil, err
	}

	out := make([]containerFields, 0, len(list.Items))

	for _, r := range list.Items {
		f := containerFields{id: r.Metadata().ID()}

		// The spec may hold environment values, so an error names the type
		// and never the content.
		b, err := yaml.Marshal(r.Spec())
		if err != nil {
			return nil, fmt.Errorf("the %s resource of container %s cannot be read", t, f.id)
		}

		if err := yaml.Unmarshal(b, &f); err != nil {
			return nil, fmt.Errorf("the %s resource of container %s has an unknown form", t, f.id)
		}

		out = append(out, f)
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
