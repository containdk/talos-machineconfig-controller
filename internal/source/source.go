// Package source fetches Flux source artifacts and keeps pinned snapshots of
// the tokenized configurations a rollout started with.
package source

import (
	"context"
	"io/fs"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
	"github.com/containdk/talos-machineconfig-controller/pkg/machineconfig"
)

// Artifact is a fetched, verified and extracted source artifact.
type Artifact struct {
	// Revision as reported by the source, such as main@sha1:<hex>.
	Revision string
	// Digest of the artifact archive as reported by the source and verified.
	Digest string
	// FS holds only the extracted files under the requested path.
	FS fs.FS
}

// Fetcher resolves a MachineConfigSet's source to a ready artifact.
type Fetcher interface {
	// Fetch returns ErrNotReady when the source has no ready artifact yet.
	Fetch(ctx context.Context, ref v1alpha1.SourceReference, defaultNamespace, path string) (*Artifact, error)
}

// Snapshot is the pinned content of one rollout. It holds tokenized
// configurations only, so storing it in a ConfigMap stores no secret.
type Snapshot struct {
	Revision string
	Nodes    []machineconfig.NodeConfig
}

// SnapshotStore persists snapshots, one per rollout, owned by the MachineConfigSet.
type SnapshotStore interface {
	// Save stores the snapshot and returns the object name.
	Save(ctx context.Context, owner *v1alpha1.MachineConfigSet, digest string, s Snapshot) (string, error)
	// Load returns ErrSnapshotNotFound when the object is gone.
	Load(ctx context.Context, namespace, name string) (*Snapshot, error)
	// Delete removes a snapshot; a missing object is not an error.
	Delete(ctx context.Context, namespace, name string) error
}
