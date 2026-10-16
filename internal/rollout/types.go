// Package rollout decides, from persisted status and fresh observations, what a
// MachineConfigSet does next. It is pure: no I/O, no clock, no clients. The
// controller observes, calls Decide, persists the returned status, and then
// executes the returned actions. Because status is persisted before actions run,
// a restart re-observes and decides again, and every action is safe to repeat.
package rollout

import (
	"time"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
)

// DesiredNode is one node of the desired state.
type DesiredNode struct {
	Name    string
	Address string
	Role    string // "controlplane" or "worker"
	// Digest of the resolved configuration, from machineconfig.Digest.
	Digest string
}

// Desired is the desired state from the source, or from the pinned snapshot
// while a rollout is active.
type Desired struct {
	Revision string
	// Digest identifies the rollout, see v1alpha1.RolloutStatus.Digest.
	Digest string
	Nodes  []DesiredNode
}

// Observation is what the controller saw of one node in this reconcile.
type Observation struct {
	// TalosReachable is false when the node's Talos API did not answer.
	TalosReachable bool
	// Address is the Talos API address that answered, empty when unreachable.
	// Decide records it in NodeStatus.Address, which section 7.1 of the plan
	// needs when a change moves a node's address. When it is empty, Decide
	// falls back to the desired address for a node it has no address for.
	Address string

	// InSync is true when the active configuration equals the desired one.
	InSync bool
	// NeedsReboot is true when the difference contains Reboot-class paths.
	NeedsReboot bool
	// RebootPaths are the Reboot-class paths, at most 10.
	RebootPaths []string

	// BootID is the node's current boot ID, empty when unreachable.
	BootID string
	// TalosHealthy is true when the stage is running and all services are healthy.
	TalosHealthy bool

	// KubeReady is true when the Kubernetes Node is Ready without problems.
	KubeReady bool
	// Unschedulable mirrors the Node's spec.unschedulable.
	Unschedulable bool

	// DrainDone, DrainBlockedBy and DrainMigrating come from the last drain step,
	// if one ran. Migrating pods are live-migrating VMs: progress, not a block.
	DrainDone      bool
	DrainBlockedBy []string
	DrainMigrating []string
	// DrainAttachedVolumes are volumes still attached after the pods left.
	// DrainDone stays false until they detach.
	DrainAttachedVolumes []string

	// EtcdMember is true for control-plane nodes; EtcdHealthy only means anything then.
	EtcdMember  bool
	EtcdHealthy bool
}

// ClusterObservation is what the controller saw of the cluster as a whole.
type ClusterObservation struct {
	// Unavailable lists nodes of the cluster that are not ready, including nodes
	// outside this MachineConfigSet. Used against the disruption budget.
	Unavailable []string
	// EtcdMembers and EtcdHealthyMembers count the cluster's voting members.
	EtcdMembers        int
	EtcdHealthyMembers int
	// ChecksPassing is the conjunction of all CEL health checks.
	ChecksPassing bool
	ChecksMessage string
	// ControllerNode is the node running this controller when it runs in the target
	// cluster, empty otherwise. The controller never reboots the node it runs on.
	ControllerNode string
	// HoldsLease is true when this set holds the cluster's disruption lease.
	// Disruptive steps (Draining onwards) require it.
	HoldsLease bool
}

// Input to Decide.
type Input struct {
	Now    time.Time
	Policy v1alpha1.RolloutPolicy
	Budget int

	// ApprovedDigest is the approval in effect: spec.rollout.approvedReboot.digest,
	// or the break-glass annotation. Empty means none.
	ApprovedDigest string
	// ResumeRequested is true when the resume annotation has a new value.
	ResumeRequested bool

	// Status is the persisted status of the MachineConfigSet.
	Status v1alpha1.MachineConfigSetStatus
	// Desired is the source's desired state. While a rollout is active the
	// controller passes the pinned snapshot's desired state instead.
	Desired Desired
	// Nodes maps node name to its observation. A node missing here was not observed.
	Nodes   map[string]Observation
	Cluster ClusterObservation
}

// ActionType is a side effect for the controller to execute after persisting status.
type ActionType string

const (
	// ActionPin saves the snapshot for Desired and starts the rollout.
	ActionPin ActionType = "Pin"
	// ActionUnpin deletes the snapshot of a finished rollout.
	ActionUnpin ActionType = "Unpin"
	// ActionAcquireLease acquires the cluster's disruption lease.
	ActionAcquireLease ActionType = "AcquireLease"
	// ActionReleaseLease releases it.
	ActionReleaseLease ActionType = "ReleaseLease"
	// ActionApplyNoReboot applies the node's desired configuration live.
	ActionApplyNoReboot ActionType = "ApplyNoReboot"
	// ActionCordon cordons the node. The result is reported in the next status via
	// CordonedByController, which Decide already set optimistically.
	ActionCordon ActionType = "Cordon"
	// ActionDrainStep runs one incremental drain step.
	ActionDrainStep ActionType = "DrainStep"
	// ActionApplyStaged stages the node's desired configuration for the next boot.
	// Decide always emits it immediately followed by ActionReboot, so the reboot
	// runs only if staging succeeded. Talos offers no cheap read of staged config.
	ActionApplyStaged ActionType = "ApplyStaged"
	// ActionReboot reboots the node. Decide records the BootID before emitting it,
	// and never emits it twice for one node in one rollout.
	ActionReboot ActionType = "Reboot"
	// ActionUncordon uncordons the node.
	ActionUncordon ActionType = "Uncordon"
)

// Action is one side effect.
type Action struct {
	Type ActionType
	Node string // empty for set-wide actions
}

// Event is a Kubernetes event to record.
type Event struct {
	Warning bool
	Reason  string
	Message string
}

// Decision is the output of Decide.
type Decision struct {
	// Status replaces the persisted status. Conditions are set by Decide too.
	Status v1alpha1.MachineConfigSetStatus
	// Actions run in order after Status is persisted. The controller stops at the
	// first failing action, records the error on the node, and requeues.
	Actions []Action
	Events  []Event
	// RequeueAfter is when Decide wants to be called again. Zero means use the
	// MachineConfigSet's interval.
	RequeueAfter time.Duration
}
