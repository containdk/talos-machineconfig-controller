package source

import "errors"

var (
	// ErrNotReady means the source exists but has no ready artifact.
	ErrNotReady = errors.New("source has no ready artifact")
	// ErrNamespaceNotAllowed means the source namespace is not trusted.
	ErrNamespaceNotAllowed = errors.New("source namespace not allowed")
	// ErrSnapshotNotFound means a pinned snapshot no longer exists.
	ErrSnapshotNotFound = errors.New("snapshot not found")
)
