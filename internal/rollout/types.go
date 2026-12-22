// Package rollout decides, from persisted status and fresh observations, what a
// MachineConfigSet does next. It is pure: no I/O, no clock, no clients. The
// controller observes, calls Decide, persists the returned status, and then
// executes the returned actions. Because status is persisted before actions run,
// a restart re-observes and decides again, and every action is safe to repeat.
package rollout

import (
	"time"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
	"github.com/containdk/talos-machineconfig-controller/internal/window"
)

// DesiredNode is one node of the desired state.
type DesiredNode struct {
	Name    string
	Address string
	Role    string // "controlplane" or "worker"
	// Digest of the resolved configuration, from machineconfig.Digest.
	Digest string
	// TalosVersion the configuration was composed for, from its installer
	// image, or empty when the configuration names none. A node on another
	// version is held until an upgrade brings it to this one.
	TalosVersion string
	// Installer is the installer image reference the configuration names,
	// or empty. A Talos upgrade by this controller needs it to carry a digest.
	Installer string
	// Kubernetes lists the Kubernetes components whose image the
	// configuration names, with the version of each image tag. A node that
	// runs another version is held or upgraded, see kubernetesPlan.
	Kubernetes []ComponentVersion
}

// Kubernetes components a configuration names an image for.
const (
	ComponentKubelet           = "kubelet"
	ComponentAPIServer         = "kube-apiserver"
	ComponentControllerManager = "kube-controller-manager"
	ComponentScheduler         = "kube-scheduler"
)

// ComponentVersion is the version a configuration names for one Kubernetes component.
type ComponentVersion struct {
	Component string
	// Version is the leading vX.Y.Z of the image tag.
	Version string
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
	// Maintenance is true when the node runs Talos in maintenance mode and
	// has no machine configuration. TalosReachable is false then, since the
	// cluster's credentials do not reach it.
	Maintenance bool
	// Address is the Talos API address that answered, empty when unreachable.
	// Decide records it in NodeStatus.Address, which section 7.1 of the plan
	// needs when a change moves a node's address. When it is empty, Decide
	// falls back to the desired address for a node it has no address for.
	Address string

	// InSync is true when the active configuration equals the desired one.
	// In a step of a Kubernetes upgrade, the desired one is the step's
	// intermediate configuration, see StepComponents; so for
	// PersistedInSync, NeedsReboot and Changes.
	InSync bool
	// PersistedInSync is true when the persisted configuration, the one the node
	// boots with, equals the desired one. During a try the active one matches
	// and this does not; after a staged apply it is the other way round.
	PersistedInSync bool
	// PersistedMissing is true when the node has no persisted MachineConfig
	// resource. Decide then works PersistedInSync out itself, see
	// resolveMissingPersisted.
	PersistedMissing bool
	// NeedsReboot is true when the difference contains Reboot-class paths.
	NeedsReboot bool
	// RebootPaths are the Reboot-class paths, at most 10.
	RebootPaths []string
	// Changes are the differing paths between desired and active, with their
	// class, for status. Never values. ChangeCount is the untruncated number.
	Changes     []v1alpha1.ConfigChange
	ChangeCount int

	// BootID is the node's current boot ID, empty when unreachable.
	BootID string
	// TalosVersion the node runs, such as v1.14.1, empty when unknown.
	TalosVersion string
	// TalosHealthy is true when the stage is running and all services and all
	// containers Talos runs are healthy.
	TalosHealthy bool
	// UnhealthyContainers names the containers TalosHealthy is false for.
	UnhealthyContainers []string
	// KubernetesAbsent is true when the node's service list was read and holds
	// neither the kubelet nor etcd. Only read with ClusterObservation.NoKubernetes.
	KubernetesAbsent bool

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
	// EtcdHealthy is false when the member reports errors or has an alarm raised.
	EtcdMember  bool
	EtcdHealthy bool
	// EtcdLearner is true while the member is still joining. A learner does not vote.
	EtcdLearner bool
	// APIServerReady is true when the kube-apiserver pod on a control plane is
	// running and ready. Node Ready only means the kubelet runs.
	APIServerReady bool
	// KubeletVersion is the kubelet version the Kubernetes Node reports, as
	// vX.Y.Z, empty when unknown.
	KubeletVersion string
	// APIServerVersion is the version of the kube-apiserver on a control
	// plane, from the tag of its static pod's image, as vX.Y.Z, empty when
	// unknown.
	APIServerVersion string
	// ActiveKubernetes lists the Kubernetes components whose image the
	// node's active configuration names, with the version of each tag.
	ActiveKubernetes []ComponentVersion
	// StepError says why the intermediate configuration of the rollout's
	// Kubernetes step could not be built for the node, without
	// configuration content. InSync and PersistedInSync are then false.
	StepError string

	// ApprovalRecords are the approval uses recorded in the node's META
	// partition. The controller reads them only while an approval for the
	// desired digest is in effect.
	ApprovalRecords []ApprovalRecord
	// ApprovalKeyForeign is true when the META key the controller records
	// approval uses in holds a value it did not write.
	ApprovalKeyForeign bool
}

// ApprovalRecord is one use of an approval, as recorded on a node.
type ApprovalRecord struct {
	Digest string
	ID     string
	Run    string
}

// ClusterObservation is what the controller saw of the cluster as a whole.
type ClusterObservation struct {
	// NoKubernetes is true when the TalosCluster says its nodes run no
	// Kubernetes. Decide then skips the cordon, the drain, the Node and the
	// etcd checks, and holds while a node contradicts it. The controller lists
	// in Unavailable the nodes whose Talos health is not good.
	NoKubernetes bool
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
	// Remote is true when the controller does not run in this cluster. Only
	// then may the only control plane of the cluster be rebooted.
	Remote bool
	// KubernetesAPIDown is true when the cluster's Kubernetes API did not
	// answer: the client could not be built or the node list failed without
	// an answer from the API server.
	KubernetesAPIDown bool
	// Holds lists reasons no change may start or progress on this cluster
	// right now, such as a tuppr upgrade in progress. Each is one sentence.
	// A node already mid-try or mid-reboot finishes; nothing new is issued.
	Holds []string
}

// Input to Decide.
type Input struct {
	Now    time.Time
	Policy v1alpha1.RolloutPolicy
	Budget int
	// Mode is spec.mode. In DiffOnly, Decide reports and emits no action.
	Mode v1alpha1.ConfigMode

	// ApprovedDigest is the approval in effect: spec.rollout.approvedReboot.digest,
	// or the break-glass annotation. Empty means none.
	ApprovedDigest string
	// ApprovalID is the ID of that approval, empty when it has none.
	ApprovalID string
	// ResumeRequested is true when the resume annotation has a new value.
	ResumeRequested bool
	// Held maps each node an operator holds out of rollouts to where the
	// hold was set, for the node's message.
	Held map[string]string

	// Window is spec.rollout.window, compiled by the controller, which loads
	// its time zone. Nil means no window: disruptive operations start at
	// any time.
	Window *window.Schedule
	// WindowError says why spec.rollout.window could not be compiled. No
	// disruptive operation starts while it is set.
	WindowError string

	// Status is the persisted status of the MachineConfigSet.
	Status v1alpha1.MachineConfigSetStatus
	// Desired is the source's desired state. While a rollout is active the
	// controller passes the pinned snapshot's desired state instead.
	Desired Desired
	// Newer is the revision and digest the source serves while a paused
	// rollout is pinned to an older one, when its digest differs. Decide
	// replaces the paused rollout with it when that is safe. Empty otherwise.
	Newer Desired
	// Nodes maps node name to its observation. A node missing here was not observed.
	Nodes   map[string]Observation
	Cluster ClusterObservation
	// InFlight lists, per node, the long Talos operations the controller
	// still runs for this set, or has finished without recording the result
	// yet: ActionPullInstaller and ActionUpgrade. Decide neither issues one
	// again nor times it out while it is listed; the call's own timeout
	// bounds it.
	InFlight map[string][]ActionType
	// Replica is the controller process that calls Decide.
	Replica Replica
}

// Replica describes the controller process that calls Decide, for the
// handover of the node it runs on.
type Replica struct {
	// Identity is unique to the process: a restarted process has a new one.
	Identity string
	// LeadingSince is when this process took leadership, zero when unknown.
	LeadingSince time.Time
	// LeaseDuration is the leader-election lease duration. A handover's
	// deadline is three of them after it is recorded.
	LeaseDuration time.Duration
	// Standbys are the identities of the other running replicas on another
	// node than Cluster.ControllerNode.
	Standbys []string
	// Adopting is true until this process has settled the set once: its first
	// decision for it, or until a takeover it is waiting on is verified. A
	// rollout with a disruptive step in flight is then held unless the
	// handover or the expected single control-plane reboot is verified.
	Adopting bool
	// Busy names other MachineConfigSets with a node in a disruptive phase,
	// or with a Talos call running in this process.
	// The replica does not hand over while there is one, so its successor
	// never takes over a disruptive step it did not see start.
	Busy []string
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
	// ActionDryRun asks the node to validate the desired configuration against
	// its own state without applying it. Nothing changes on the node.
	ActionDryRun ActionType = "DryRun"
	// ActionApplyTry applies the desired configuration in Talos's TRY mode: it
	// becomes active but not persisted, and the node reverts it on its own after
	// TryTimeout unless ActionCommit follows. The controller never issues a second
	// try while the first may be active, since Talos would take the tried
	// configuration as the revert target.
	ActionApplyTry ActionType = "ApplyTry"
	// ActionCommit persists the tried configuration with a NO_REBOOT apply of the
	// same bytes, which also cancels the try timer.
	ActionCommit ActionType = "Commit"
	// ActionCordon cordons the node. The result is reported in the next status via
	// CordonedByController, which Decide already set optimistically.
	ActionCordon ActionType = "Cordon"
	// ActionDrainStep runs one incremental drain step.
	ActionDrainStep ActionType = "DrainStep"
	// ActionApplyStaged persists the desired configuration for the next boot
	// without activating it. Decide verifies it through PersistedInSync before
	// it emits ActionReboot.
	ActionApplyStaged ActionType = "ApplyStaged"
	// ActionPullInstaller pulls the installer image of a Talos upgrade on the
	// node. Nothing on the node changes but its image store. The controller
	// records the outcome in NodeStatus.Upgrade and runs the next action even
	// when it fails, so one node's failure does not hide another's.
	ActionPullInstaller ActionType = "PullInstaller"
	// ActionUpgrade installs the Talos version of the installer into the
	// node's inactive boot slot, without a reboot. ActionReboot follows in
	// a later decision. Repeating it before the reboot installs again.
	ActionUpgrade ActionType = "Upgrade"
	// ActionReboot reboots the node. Decide records the BootID before emitting it.
	ActionReboot ActionType = "Reboot"
	// ActionUncordon uncordons the node.
	ActionUncordon ActionType = "Uncordon"
	// ActionHandOver gives up leadership, so that another replica drains
	// the node this one runs on. Status already holds the handover record.
	ActionHandOver ActionType = "HandOver"
)

// Disrupts reports whether an action of this type changes or disrupts a
// node under the rollout's approval when it is not a plain live change. The
// controller records the approval's use on the node before running one.
func (t ActionType) Disrupts() bool {
	switch t {
	case ActionCordon, ActionDrainStep, ActionApplyStaged, ActionUpgrade, ActionReboot:
		return true
	}
	return false
}

// Action is one side effect.
type Action struct {
	Type ActionType
	Node string // empty for set-wide actions
	// TryTimeout is set on ActionApplyTry: when the node reverts on its own.
	TryTimeout time.Duration
	// Deadline is set on ActionCommit: the controller must not send the commit
	// after it, so the call carries it as its context deadline. Zero means none.
	Deadline time.Time
	// ExpectBootID is set on ActionCommit: immediately before the call the
	// controller re-reads the node's boot ID and active configuration, and
	// sends nothing unless the boot ID matches and the active configuration is
	// the desired one. A node that rebooted or reverted has dropped the try.
	ExpectBootID string
	// ForfeitEtcd is set on ActionReboot for an etcd member in a cluster with
	// more than one: the controller asks the member to forfeit leadership
	// first, so the reboot does not take the leader down mid-term.
	ForfeitEtcd bool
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
	// Adopted is true once the process may stop passing Replica.Adopting for
	// this set, after the status is persisted.
	Adopted bool
}
