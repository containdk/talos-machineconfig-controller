// Package talos wraps the Talos machinery client behind the operations this
// controller uses. Every call targets one node by its Talos API address.
package talos

import (
	"context"
	"errors"
	"time"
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
	// UnhealthyServices lists services that are neither finished nor running and healthy.
	UnhealthyServices []string
	// UnhealthyContainers lists the containers declared by ContainerConfig
	// documents that do not run as declared: one not running, one failing its
	// health check, or one whose current image is not pulled.
	UnhealthyContainers []string
	// Kubernetes is true when the node has a kubelet or an etcd service.
	Kubernetes bool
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
	// PersistedConfig returns the configuration the node boots with: the
	// MachineConfig resource with ID "persistent". A try changes only the active
	// one; a staged apply changes only this one. ErrNotPersisted means the node
	// has none: Talos 1.14 creates it only on a no-reboot or staged apply, not
	// when the node boots from its STATE partition alone.
	PersistedConfig(ctx context.Context, node string) ([]byte, error)
	// Apply applies a resolved configuration. dryRun returns Talos's summary without applying.
	Apply(ctx context.Context, node string, cfg []byte, mode ApplyMode, dryRun bool) (ApplyResult, error)
	// ApplyTry activates cfg without persisting it. The node reverts to its
	// persisted configuration after timeout unless a NO_REBOOT apply follows.
	ApplyTry(ctx context.Context, node string, cfg []byte, timeout time.Duration) (ApplyResult, error)
	// PullImage pulls an image into the system containerd namespace, where
	// Upgrade looks for the installer. Pulling an image already present is
	// cheap, so it is safe to repeat.
	PullImage(ctx context.Context, node, image string) error
	// Upgrade installs the Talos version of the installer image into the
	// node's inactive boot slot with LifecycleService.Upgrade, without a
	// reboot. The node boots it on its next reboot. An installer that exits
	// non-zero returns ErrUpgradeFailed. The image must have been pulled.
	Upgrade(ctx context.Context, node, image string) error
	// Reboot requests a normal reboot.
	Reboot(ctx context.Context, node string) error
	// EtcdForfeitLeadership asks the member on a control-plane node to hand
	// etcd leadership to another member. A member that does not lead returns
	// without error.
	EtcdForfeitLeadership(ctx context.Context, node string) error
	// Version returns the Talos version the node runs, such as v1.14.1.
	Version(ctx context.Context, node string) (string, error)
	// BootID identifies the current boot; it changes across a reboot.
	BootID(ctx context.Context, node string) (string, error)
	// Health returns the Talos view of a node.
	Health(ctx context.Context, node string) (NodeHealth, error)
	// EtcdMembers lists members as seen from a control-plane node.
	EtcdMembers(ctx context.Context, node string) ([]EtcdMember, error)
	// EtcdHealthy reports whether the etcd member on a control-plane node is
	// healthy: its status reports no errors and no alarm is raised for it.
	EtcdHealthy(ctx context.Context, node string) (bool, error)
	// MaintenanceMode reports whether the node runs Talos in maintenance
	// mode: booted without a machine configuration and waiting for one. Talos
	// then serves its API with a certificate of its own and without asking
	// for a client certificate, so the cluster's talosconfig cannot reach it,
	// and this call asks without credentials. It sends nothing but the read
	// of the machine status. An error means the question went unanswered.
	MaintenanceMode(ctx context.Context, node string) (bool, error)
	// MetaValue reads one key of the node's META partition, which keeps its
	// values across reboots, upgrades and restores of any Kubernetes cluster.
	// It reports false for a key that holds no value.
	MetaValue(ctx context.Context, node string, key uint8) (string, bool, error)
	// WriteMeta writes one key of the node's META partition. Talos refuses
	// the keys it reserves for itself.
	WriteMeta(ctx context.Context, node string, key uint8, value []byte) error
	Close() error
}

// Factory builds a Client from a talosconfig.
type Factory interface {
	// New connects using the talosconfig bytes and optional context name.
	// It never falls back to an insecure connection.
	New(ctx context.Context, talosconfig []byte, contextName string) (Client, error)
}

var (
	// ErrUnreachable wraps connection failures, so callers can tell an
	// unreachable node from a node that rejected a request.
	ErrUnreachable = errors.New("talos api unreachable")
	// ErrNotPersisted means the node has no persisted configuration.
	ErrNotPersisted = errors.New("no persisted machine configuration")
	// ErrRejected wraps an InvalidArgument from an apply: the node refused the
	// configuration. The message never carries configuration values.
	ErrRejected = errors.New("configuration rejected by the node")
	// ErrUpgradeFailed means the installer of an upgrade ran and exited
	// non-zero. Talos reports that in the stream, not as an error.
	ErrUpgradeFailed = errors.New("talos installer exited non-zero")
)
