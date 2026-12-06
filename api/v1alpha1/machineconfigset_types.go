package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Annotations an operator sets on a MachineConfigSet.
const (
	// AnnotationResume resumes a paused rollout when its value differs from
	// status.lastHandledResume. Any new value works; a timestamp is conventional.
	AnnotationResume = "talos.netic.dk/resume"

	// AnnotationApproveReboot is the break-glass approval path. Its value is a rollout
	// digest, optionally followed by a slash and an approval ID, as in
	// sha256:<hex>/<id>. The approval committed in spec.rollout.approvedReboot
	// is the normal path.
	AnnotationApproveReboot = "talos.netic.dk/approve-reboot"

	// AnnotationHoldNodes is the break-glass hold: a comma-separated list of
	// node names kept out of every rollout, in addition to spec.rollout.heldNodes.
	AnnotationHoldNodes = "talos.netic.dk/hold-nodes"
)

// Condition types.
const (
	ConditionReady            = "Ready"
	ConditionReconciling      = "Reconciling"
	ConditionStalled          = "Stalled"
	ConditionSourceReady      = "SourceReady"
	ConditionHealthy          = "Healthy"
	ConditionRebootRequired   = "RebootRequired"
	ConditionApprovalRequired = "ApprovalRequired"
)

// RebootPolicy says whether the controller may reboot nodes after an approval.
// +kubebuilder:validation:Enum=Never;Manual
type RebootPolicy string

const (
	// RebootPolicyNever never reboots. A change that needs a reboot pauses the rollout.
	RebootPolicyNever RebootPolicy = "Never"
	// RebootPolicyManual reboots once the rollout digest has been approved.
	RebootPolicyManual RebootPolicy = "Manual"
)

// TalosUpgradePolicy says who upgrades Talos when the installer image in Git
// names another Talos version than a node runs.
// +kubebuilder:validation:Enum=External;Controller
type TalosUpgradePolicy string

const (
	// TalosUpgradeExternal leaves the upgrade to another tool, such as tuppr.
	// A node on another version waits in Preflight until it has been upgraded.
	TalosUpgradeExternal TalosUpgradePolicy = "External"
	// TalosUpgradeController upgrades the node itself, under the same approval
	// and gates as a reboot.
	TalosUpgradeController TalosUpgradePolicy = "Controller"
)

// KubernetesUpgradePolicy says who upgrades the Kubernetes components when
// their images in Git name another version than a node runs.
// +kubebuilder:validation:Enum=External;Controller
type KubernetesUpgradePolicy string

const (
	// KubernetesUpgradeExternal leaves the upgrade to another tool, such as
	// tuppr. A node whose configuration names a newer version waits in
	// Preflight until it has been upgraded.
	KubernetesUpgradeExternal KubernetesUpgradePolicy = "External"
	// KubernetesUpgradeController upgrades the components itself, one
	// component and one node at a time in the order the Kubernetes version
	// skew policy allows, once the rollout digest is approved.
	KubernetesUpgradeController KubernetesUpgradePolicy = "Controller"
)

// KubernetesStep is the step of a Kubernetes upgrade a rollout is in. Each
// step moves the components it names, and those of the steps before it, to
// the version in Git on every node in turn.
// +kubebuilder:validation:Enum=APIServer;ControllerManagerScheduler;Kubelet;Configuration
type KubernetesStep string

const (
	// KubernetesStepAPIServer moves kube-apiserver on each control plane.
	KubernetesStepAPIServer KubernetesStep = "APIServer"
	// KubernetesStepControllerManagerScheduler moves kube-controller-manager
	// and kube-scheduler on each control plane.
	KubernetesStepControllerManagerScheduler KubernetesStep = "ControllerManagerScheduler"
	// KubernetesStepKubelet moves the kubelet on each control plane, then on
	// each worker.
	KubernetesStepKubelet KubernetesStep = "Kubelet"
	// KubernetesStepConfiguration applies the rest of the configuration
	// after the upgrade, as any rollout does.
	KubernetesStepConfiguration KubernetesStep = "Configuration"
)

// SourceReference points at a Flux source.
type SourceReference struct {
	// +kubebuilder:validation:Enum=GitRepository
	// +kubebuilder:default=GitRepository
	Kind string `json:"kind"`

	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// Namespace of the source. Defaults to the MachineConfigSet's namespace.
	// The controller accepts only namespaces it is configured to trust.
	// +optional
	Namespace string `json:"namespace,omitempty"`
}

// RebootApproval approves the disruptive part of one run of one rollout.
type RebootApproval struct {
	// Digest is the rollout digest reported in the ApprovalRequired condition.
	// +kubebuilder:validation:Pattern=`^sha256:[a-f0-9]{64}$`
	Digest string `json:"digest"`

	// ID tells one approval of a digest from another. An approval applies to
	// one run of its rollout: once a run has used it, a later run of the same
	// digest, such as one started by drift, needs an approval with a new ID.
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`
	// +optional
	ID string `json:"id,omitempty"`
}

// ApprovalClaim records that a rollout run uses an approval. The controller
// sets it right before the first step the approval admits, and writes the
// same record to the META partition of each node before it disrupts that
// node, so the use outlives a restore of the cluster that holds this status.
type ApprovalClaim struct {
	// Digest of the approval.
	Digest string `json:"digest"`
	// ID of the approval, empty for an approval without one.
	// +optional
	ID string `json:"id,omitempty"`
	// Run identifies this use of the approval.
	Run string `json:"run"`
	// ClaimedAt is when the run first used the approval.
	ClaimedAt metav1.Time `json:"claimedAt"`
}

// DrainPolicy controls node draining before a reboot.
type DrainPolicy struct {
	// Timeout for all evictions on one node to complete. Size it for what a drain moves, such as VM live migration.
	// +kubebuilder:default="30m"
	// +optional
	Timeout metav1.Duration `json:"timeout,omitempty"`
}

// Weekday is a day of the week.
// +kubebuilder:validation:Enum=Monday;Tuesday;Wednesday;Thursday;Friday;Saturday;Sunday
type Weekday string

// UpgradeWindow is the time during which disruptive node operations may run.
// It is open while any of its recurring or absolute windows is open.
// +kubebuilder:validation:XValidation:rule="(has(self.recurring) && size(self.recurring) > 0) || (has(self.ranges) && size(self.ranges) > 0)",message="a window needs at least one recurring window or range"
type UpgradeWindow struct {
	// TimeZone is the IANA time zone the recurring windows are read in,
	// such as Europe/Copenhagen.
	// +kubebuilder:default=UTC
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	// +optional
	TimeZone string `json:"timeZone,omitempty"`

	// Recurring lists windows that repeat every week.
	// +optional
	// +kubebuilder:validation:MaxItems=16
	Recurring []RecurringWindow `json:"recurring,omitempty"`

	// Ranges lists windows with a fixed start and end.
	// +optional
	// +kubebuilder:validation:MaxItems=16
	Ranges []WindowRange `json:"ranges,omitempty"`
}

// RecurringWindow opens at a wall-clock time on the given days, in the
// window's time zone, and stays open for a duration of elapsed time.
// +kubebuilder:validation:XValidation:rule="duration(self.duration) > duration('0s') && duration(self.duration) <= duration('168h')",message="duration must be more than zero and at most 168h"
type RecurringWindow struct {
	// Days the window opens on. A window that crosses midnight belongs to
	// the day it opens.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=7
	// +listType=set
	Days []Weekday `json:"days"`

	// Start is the opening time as HH:MM, 24-hour.
	// +kubebuilder:validation:Pattern=`^([01][0-9]|2[0-3]):[0-5][0-9]$`
	Start string `json:"start"`

	// Duration is how long the window stays open, such as 4h.
	Duration metav1.Duration `json:"duration"`
}

// WindowRange is a window with a fixed start and end.
// +kubebuilder:validation:XValidation:rule="self.end > self.start",message="end must be after start"
type WindowRange struct {
	Start metav1.Time `json:"start"`
	End   metav1.Time `json:"end"`
}

// HealthCheck is a CEL expression evaluated against objects in the target cluster.
// The expression sees the object as `object` and must return a bool.
type HealthCheck struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`

	// +optional
	Name string `json:"name,omitempty"`
	// +optional
	Namespace string `json:"namespace,omitempty"`
	// +optional
	LabelSelector *metav1.LabelSelector `json:"labelSelector,omitempty"`

	// +kubebuilder:validation:MinLength=1
	Expr string `json:"expr"`
}

// HealthCheckPolicy gates progression from one node to the next.
type HealthCheckPolicy struct {
	// +kubebuilder:default="10m"
	// +optional
	Timeout metav1.Duration `json:"timeout,omitempty"`

	// StabilizationPeriod after a non-disruptive apply.
	// +kubebuilder:default="30s"
	// +optional
	StabilizationPeriod metav1.Duration `json:"stabilizationPeriod,omitempty"`

	// RebootStabilizationPeriod after a node returns from a reboot.
	// +kubebuilder:default="60s"
	// +optional
	RebootStabilizationPeriod metav1.Duration `json:"rebootStabilizationPeriod,omitempty"`

	// +optional
	Checks []HealthCheck `json:"checks,omitempty"`
}

// RolloutPolicy controls how changes reach nodes.
type RolloutPolicy struct {
	// +kubebuilder:default=Manual
	// +optional
	RebootPolicy RebootPolicy `json:"rebootPolicy,omitempty"`

	// TalosUpgrade says whether this controller upgrades Talos on a node whose
	// version differs from the one its configuration was composed for.
	// +kubebuilder:default=External
	// +optional
	TalosUpgrade TalosUpgradePolicy `json:"talosUpgrade,omitempty"`

	// KubernetesUpgrade says whether this controller upgrades the Kubernetes
	// components on a node whose configuration names a newer version than it
	// runs.
	// +kubebuilder:default=External
	// +optional
	KubernetesUpgrade KubernetesUpgradePolicy `json:"kubernetesUpgrade,omitempty"`

	// ApprovedReboot approves the disruptive part of one rollout, by digest:
	// its reboots, Talos upgrades and Kubernetes upgrades.
	// +optional
	ApprovedReboot *RebootApproval `json:"approvedReboot,omitempty"`

	// HeldNodes names nodes the controller keeps out of every rollout. A held
	// node is not dry-run, applied, drained or rebooted; one already in the
	// middle of a try or a reboot finishes that step first.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MinLength=1
	HeldNodes []string `json:"heldNodes,omitempty"`

	// Window limits when disruptive node operations start: a drain with its
	// reboot or Talos upgrade, and a Kubernetes upgrade step. Live changes
	// are not limited. Without a window they start at any time.
	// +optional
	Window *UpgradeWindow `json:"window,omitempty"`

	// +optional
	Drain DrainPolicy `json:"drain,omitempty"`

	// RebootTimeout bounds how long a node may take to return after a reboot.
	// +kubebuilder:default="20m"
	// +optional
	RebootTimeout metav1.Duration `json:"rebootTimeout,omitempty"`

	// Cooldown is the pause after one node completes before the next one starts.
	// +kubebuilder:default="1m"
	// +optional
	Cooldown metav1.Duration `json:"cooldown,omitempty"`

	// +optional
	HealthChecks HealthCheckPolicy `json:"healthChecks,omitempty"`
}

// ConfigMode says whether the controller applies anything.
// +kubebuilder:validation:Enum=DiffOnly;Reconcile
type ConfigMode string

const (
	// ModeDiffOnly observes and reports each node's changes in status and applies nothing.
	// Run it until every node reports no changes: that proves the tree in Git
	// reproduces what the nodes run.
	ModeDiffOnly ConfigMode = "DiffOnly"
	// ModeReconcile applies changes.
	ModeReconcile ConfigMode = "Reconcile"
)

// MachineConfigSetSpec is the desired machine configuration of one cluster's nodes.
type MachineConfigSetSpec struct {
	ClusterRef LocalObjectReference `json:"clusterRef"`
	SourceRef  SourceReference      `json:"sourceRef"`

	// Mode defaults to DiffOnly, so a new set applies nothing until an operator
	// has seen the changes it would make.
	// +kubebuilder:default=DiffOnly
	// +optional
	Mode ConfigMode `json:"mode,omitempty"`

	// Path in the artifact to the directory with one subdirectory per node,
	// such as clusters/<cluster>/talos.
	// +kubebuilder:validation:MinLength=1
	Path string `json:"path"`

	// Interval between drift checks when the source does not change.
	// +kubebuilder:default="10m"
	// +optional
	Interval metav1.Duration `json:"interval,omitempty"`

	// Suspend stops all reconciliation, including drift detection.
	// +optional
	Suspend bool `json:"suspend,omitempty"`

	// +optional
	Rollout RolloutPolicy `json:"rollout,omitempty"`
}

// RolloutPhase is the phase of a whole rollout.
// +kubebuilder:validation:Enum=Progressing;AwaitingApproval;Paused;Failed;Completed
type RolloutPhase string

const (
	RolloutProgressing      RolloutPhase = "Progressing"
	RolloutAwaitingApproval RolloutPhase = "AwaitingApproval"
	RolloutPaused           RolloutPhase = "Paused"
	RolloutFailed           RolloutPhase = "Failed"
	RolloutCompleted        RolloutPhase = "Completed"
)

// NodePhase is the phase of one node within a rollout.
type NodePhase string

const (
	NodeInSync           NodePhase = "InSync"
	NodePending          NodePhase = "Pending"
	NodePreflight        NodePhase = "Preflight"
	NodeAwaitingApproval NodePhase = "AwaitingApproval"
	NodeApplying         NodePhase = "Applying"
	NodeCommitting       NodePhase = "Committing"
	NodeOutOfSync        NodePhase = "OutOfSync"
	NodeDraining         NodePhase = "Draining"
	NodeStaging          NodePhase = "Staging"
	NodeUpgrading        NodePhase = "Upgrading"
	NodeRebooting        NodePhase = "Rebooting"
	NodeRecovering       NodePhase = "Recovering"
	NodeVerifying        NodePhase = "Verifying"
	NodeCompleted        NodePhase = "Completed"
	NodePaused           NodePhase = "Paused"
	NodeFailed           NodePhase = "Failed"
	NodeAwaitingNode     NodePhase = "AwaitingNode"
	// NodeHeld is a node an operator holds out of rollouts.
	NodeHeld NodePhase = "Held"
	// NodeMaintenance is a node that runs Talos in maintenance mode, without
	// a machine configuration. The controller sends it nothing.
	NodeMaintenance NodePhase = "Maintenance"
)

// RolloutStatus describes the active or last rollout. A rollout is pinned to one
// source revision and one digest, and a newer revision waits until it ends.
type RolloutStatus struct {
	// Revision of the source artifact the rollout is pinned to.
	Revision string `json:"revision"`

	// Digest identifies the rollout: sha256 over the sorted node names and the
	// digests of their resolved configurations. Approvals name this value.
	Digest string `json:"digest"`

	// SnapshotName is the ConfigMap holding the pinned, tokenized configurations,
	// so a restarted controller continues with exactly what it started with.
	// +optional
	SnapshotName string `json:"snapshotName,omitempty"`

	Phase RolloutPhase `json:"phase"`

	// RequiresReboot is true when any node in the rollout needs a reboot.
	// +optional
	RequiresReboot bool `json:"requiresReboot,omitempty"`

	// KubernetesStep is the step of the Kubernetes upgrade this rollout is
	// in. Empty for a rollout that upgrades no Kubernetes component.
	// +optional
	KubernetesStep KubernetesStep `json:"kubernetesStep,omitempty"`

	// Approval is the approval this run uses, once it has used one.
	// +optional
	Approval *ApprovalClaim `json:"approval,omitempty"`

	// +optional
	CurrentNode string `json:"currentNode,omitempty"`

	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`
	// +optional
	CompletedAt *metav1.Time `json:"completedAt,omitempty"`

	// +optional
	Message string `json:"message,omitempty"`

	// Handover records the leading replica giving the rollout to another
	// replica before the node it runs on is drained.
	// +optional
	Handover *Handover `json:"handover,omitempty"`

	// Hold stops the rollout until an operator resumes it with the
	// talos.netic.dk/resume annotation. Nothing is sent to any node meanwhile.
	// +optional
	Hold *RolloutHold `json:"hold,omitempty"`

	// KubernetesAPIUnavailableSince is when the target cluster's Kubernetes
	// API was first seen not answering while a node was in progress. An
	// outage that lasts holds the rollout.
	// +optional
	KubernetesAPIUnavailableSince *metav1.Time `json:"kubernetesAPIUnavailableSince,omitempty"`
}

// Handover is the record a leading replica writes before it gives up
// leadership so that another replica drains and reboots the node it runs on.
type Handover struct {
	// Digest of the rollout the handover belongs to.
	Digest string `json:"digest"`

	// Node is the node the handing-over replica runs on.
	Node string `json:"node"`

	// Leader is the process identity of the replica that handed over.
	Leader string `json:"leader"`

	// Successors are the process identities of the replicas that were
	// running on other nodes when the handover was recorded. Only one of
	// them may continue the rollout.
	// +kubebuilder:validation:MaxItems=8
	Successors []string `json:"successors"`

	RecordedAt metav1.Time `json:"recordedAt"`

	// Deadline is three leader-election lease durations after RecordedAt. A
	// successor that took leadership later holds the rollout.
	Deadline metav1.Time `json:"deadline"`

	// AcceptedBy is the process identity of the successor that verified the
	// handover and continues the rollout.
	// +optional
	AcceptedBy string `json:"acceptedBy,omitempty"`
}

// RolloutHold is a pause that only an operator ends.
type RolloutHold struct {
	// Reason is a CamelCase reason, also used for the Stalled condition.
	Reason string `json:"reason"`

	// +optional
	Message string `json:"message,omitempty"`

	Since metav1.Time `json:"since"`
}

// ConfigChange is one path that differs between the desired configuration and
// the node, with its class. It never holds a value.
type ConfigChange struct {
	// +kubebuilder:validation:MaxLength=256
	Path string `json:"path"`
	// Class is Live, Reboot, Ignored, Upgrade or KubernetesVersion.
	Class string `json:"class"`
}

// NodeAction records a Talos action the controller issued for a node. It is
// persisted before the action runs, so after a crash the controller knows what
// it may have done and recovers by observing the node rather than by guessing.
type NodeAction struct {
	// Type is DryRun, ApplyTry, Commit, ApplyStaged, Upgrade or Reboot.
	Type string `json:"type"`

	// Attempt counts issues of this action within the node's current phase.
	Attempt int32 `json:"attempt"`

	IssuedAt metav1.Time `json:"issuedAt"`

	// Acknowledged is set once Talos accepted the request. An acknowledged
	// reboot is never issued again; the node's boot ID decides what happened.
	// +optional
	Acknowledged bool `json:"acknowledged,omitempty"`

	// Error of the last attempt, without configuration content.
	// +optional
	// +kubebuilder:validation:MaxLength=256
	Error string `json:"error,omitempty"`

	// Rejected is set when the node refused the configuration itself, or an
	// upgrade's installer exited non-zero, as opposed to a transport failure.
	// A rejection is not retried.
	// +optional
	Rejected bool `json:"rejected,omitempty"`
}

// TryStatus records the try in flight on a node. The commit must happen before
// the node's own revert timer fires, and only while the node still runs the
// boot the try was issued on: a commit after a revert would persist the
// reverted configuration without any check.
type TryStatus struct {
	// StartedAt is when the try was issued. Empty for a try the controller
	// adopted rather than issued, whose timer it does not know.
	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`

	// BootID the node reported when the try was issued or adopted.
	BootID string `json:"bootID"`

	// CommitDeadline is the last moment a commit may be sent. Empty when unknown.
	// +optional
	CommitDeadline *metav1.Time `json:"commitDeadline,omitempty"`
}

// UpgradeStatus records a Talos upgrade of one node within a rollout. It
// holds versions only; the installer image comes from the desired
// configuration each time it is needed.
type UpgradeStatus struct {
	// From is the Talos version the node ran when the upgrade was planned.
	From string `json:"from"`
	// To is the Talos version the configuration was composed for.
	To string `json:"to"`

	// Pulled is set once the node pulled the installer image.
	// +optional
	Pulled bool `json:"pulled,omitempty"`
	// PullAttempts counts installer pulls issued in this rollout.
	// +optional
	PullAttempts int32 `json:"pullAttempts,omitempty"`
	// PullIssuedAt is when the last pull was issued.
	// +optional
	PullIssuedAt *metav1.Time `json:"pullIssuedAt,omitempty"`
	// PullError is the error of the last pull.
	// +optional
	// +kubebuilder:validation:MaxLength=256
	PullError string `json:"pullError,omitempty"`

	// Installed is set once the installer wrote the new version to the
	// inactive boot slot and exited zero. The node boots it on its next reboot.
	// +optional
	Installed bool `json:"installed,omitempty"`
	// Done is set once the node came back on To and healthy.
	// +optional
	Done bool `json:"done,omitempty"`
}

// OperationStatus is a long Talos call running for a node outside the
// reconcile that started it.
type OperationStatus struct {
	// Type is PullInstaller or Upgrade.
	Type string `json:"type"`
	// StartedAt is when the running controller started the call.
	StartedAt metav1.Time `json:"startedAt"`
	// Progress is the last progress Talos streamed, without configuration content.
	// +optional
	// +kubebuilder:validation:MaxLength=256
	Progress string `json:"progress,omitempty"`
}

// NodeStatus is the state of one node. It never holds configuration content.
type NodeStatus struct {
	Name string `json:"name"`

	// Address is the last Talos API address that answered for this node.
	// +optional
	Address string `json:"address,omitempty"`

	// +optional
	Role string `json:"role,omitempty"`

	Phase NodePhase `json:"phase"`

	// +optional
	DesiredDigest string `json:"desiredDigest,omitempty"`
	// +optional
	AppliedDigest string `json:"appliedDigest,omitempty"`

	// RebootRequired lists that the pending change contains paths that need a reboot.
	// +optional
	RebootRequired bool `json:"rebootRequired,omitempty"`

	// RebootPaths are the configuration paths that made the change disruptive, at most 10.
	// +optional
	// +kubebuilder:validation:MaxItems=10
	RebootPaths []string `json:"rebootPaths,omitempty"`

	// Changes lists the paths that differ between Git and the node, at most 32,
	// so an operator can review a change before switching the set to Reconcile.
	// +optional
	// +kubebuilder:validation:MaxItems=32
	Changes []ConfigChange `json:"changes,omitempty"`

	// ChangeCount is the full number of differing paths, which Changes may truncate.
	// +optional
	ChangeCount int32 `json:"changeCount,omitempty"`

	// PersistedInSync is true when the configuration the node would boot with
	// equals the desired one. The active configuration can differ from it during
	// a try or after a staged apply.
	// +optional
	PersistedInSync bool `json:"persistedInSync,omitempty"`

	// CordonedByController records that this controller cordoned the node,
	// so it only ever uncordons what it cordoned.
	// +optional
	CordonedByController bool `json:"cordonedByController,omitempty"`

	// BootID observed before a reboot was requested, to recognise the node came back.
	// +optional
	BootID string `json:"bootID,omitempty"`

	// LastAction is the last Talos action issued for this node in its current phase.
	// +optional
	LastAction *NodeAction `json:"lastAction,omitempty"`

	// RebootCount is how many reboots this rollout has issued for the node. The
	// controller issues at most two without an operator's resume.
	// +optional
	RebootCount int32 `json:"rebootCount,omitempty"`

	// Try is the try in flight, from the try apply until the commit lands.
	// +optional
	Try *TryStatus `json:"try,omitempty"`

	// Upgrade is the Talos upgrade this rollout makes on the node, if any.
	// +optional
	Upgrade *UpgradeStatus `json:"upgrade,omitempty"`

	// Operation is the long Talos call the controller runs for this node
	// right now, such as an installer pull or an install, if any.
	// +optional
	Operation *OperationStatus `json:"operation,omitempty"`

	// TalosVersion the node reported, when known.
	// +optional
	TalosVersion string `json:"talosVersion,omitempty"`

	// PhaseStartTime is when the node entered its current phase. Timeouts and
	// stabilisation periods count from it.
	// +optional
	PhaseStartTime *metav1.Time `json:"phaseStartTime,omitempty"`

	// HealthySince is when health checks last started passing continuously.
	// +optional
	HealthySince *metav1.Time `json:"healthySince,omitempty"`

	// +optional
	Message string `json:"message,omitempty"`
}

// WindowStatus reports the upgrade window.
type WindowStatus struct {
	// Open is true while the window is open.
	Open bool `json:"open"`

	// ClosesAt is when the open window closes.
	// +optional
	ClosesAt *metav1.Time `json:"closesAt,omitempty"`

	// NextOpening is when the window next opens. Empty when it does not
	// open again within the controller's look-ahead of 14 days and no later
	// range is configured.
	// +optional
	NextOpening *metav1.Time `json:"nextOpening,omitempty"`

	// Message says why the window cannot be evaluated, such as an unknown
	// time zone. Such a window never opens.
	// +optional
	// +kubebuilder:validation:MaxLength=256
	Message string `json:"message,omitempty"`
}

// MachineConfigSetStatus is the observed state of a MachineConfigSet.
type MachineConfigSetStatus struct {
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// LastAppliedRevision is the source revision of the last completed rollout.
	// +optional
	LastAppliedRevision string `json:"lastAppliedRevision,omitempty"`

	// LastAppliedDigest is the digest of the last completed rollout.
	// +optional
	LastAppliedDigest string `json:"lastAppliedDigest,omitempty"`

	// LastHandledResume is the last value of the resume annotation acted on.
	// +optional
	LastHandledResume string `json:"lastHandledResume,omitempty"`

	// +optional
	Rollout *RolloutStatus `json:"rollout,omitempty"`

	// Window is the state of spec.rollout.window at the last reconcile.
	// Empty when no window is configured.
	// +optional
	Window *WindowStatus `json:"window,omitempty"`

	// Nodes is bounded by the node set in the source.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=64
	Nodes []NodeStatus `json:"nodes,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=mcs
// +kubebuilder:printcolumn:name="Cluster",type=string,JSONPath=`.spec.clusterRef.name`
// +kubebuilder:printcolumn:name="Mode",type=string,JSONPath=`.spec.mode`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.rollout.phase`
// +kubebuilder:printcolumn:name="Node",type=string,JSONPath=`.status.rollout.currentNode`
// +kubebuilder:printcolumn:name="Revision",type=string,JSONPath=`.status.lastAppliedRevision`,priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// MachineConfigSet applies the machine configuration in a source path to the nodes of one TalosCluster.
type MachineConfigSet struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   MachineConfigSetSpec   `json:"spec,omitempty"`
	Status MachineConfigSetStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// MachineConfigSetList is a list of MachineConfigSet.
type MachineConfigSetList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []MachineConfigSet `json:"items"`
}
