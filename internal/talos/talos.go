// Package talos wraps the Talos machinery client behind the operations this
// controller uses. Every call targets one node by its Talos API address.
package talos

import (
	"context"
	"errors"
)

// ApplyMode is the subset of Talos apply modes the controller uses.
type ApplyMode string

const (
	// ApplyNoReboot persists and activates the configuration on the running node.
	ApplyNoReboot ApplyMode = "NoReboot"
	// ApplyStaged persists the configuration for the next boot only.
	ApplyStaged ApplyMode = "Staged"
)

// ApplyResult reports what Talos did. ModeDetails and Warnings never contain configuration values.
type ApplyResult struct {
	Mode        string
	ModeDetails string
	Warnings    []string
}

// NodeHealth is the Talos view of a node.
type NodeHealth struct {
	// Stage is the machine stage, such as "running".
	Stage string
	// Ready is the machine status readiness reported by Talos.
	Ready bool
	// UnhealthyServices lists services that are not running and healthy.
	UnhealthyServices []string
}

// EtcdMember is one etcd member as listed by a control-plane node.
type EtcdMember struct {
	ID       uint64
	Hostname string
	Learner  bool
}

// Client talks to the nodes of one Talos cluster.
type Client interface {
	// MachineConfig returns the active machine configuration of a node, as Talos encodes it.
	MachineConfig(ctx context.Context, node string) ([]byte, error)
	// Apply applies a resolved configuration. dryRun returns Talos's summary without applying.
	Apply(ctx context.Context, node string, cfg []byte, mode ApplyMode, dryRun bool) (ApplyResult, error)
	// Reboot requests a normal reboot.
	Reboot(ctx context.Context, node string) error
	// BootID identifies the current boot; it changes across a reboot.
	BootID(ctx context.Context, node string) (string, error)
	// Health returns the Talos view of a node.
	Health(ctx context.Context, node string) (NodeHealth, error)
	// EtcdMembers lists members as seen from a control-plane node.
	EtcdMembers(ctx context.Context, node string) ([]EtcdMember, error)
	// EtcdHealthy reports whether the etcd member on a control-plane node is healthy.
	EtcdHealthy(ctx context.Context, node string) (bool, error)
	Close() error
}

// Factory builds a Client from a talosconfig.
type Factory interface {
	// New connects using the talosconfig bytes and optional context name.
	// It never falls back to an insecure connection.
	New(ctx context.Context, talosconfig []byte, contextName string) (Client, error)
}

// ErrUnreachable wraps connection failures, so callers can tell an
// unreachable node from a node that rejected a request.
var ErrUnreachable = errors.New("talos api unreachable")
