// Package controller holds the reconcilers of the talos.netic.dk kinds.
package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/clock"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
	"github.com/containdk/talos-machineconfig-controller/internal/diff"
	"github.com/containdk/talos-machineconfig-controller/internal/kubernetes"
	"github.com/containdk/talos-machineconfig-controller/internal/kubeupgrade"
	"github.com/containdk/talos-machineconfig-controller/internal/rollout"
	"github.com/containdk/talos-machineconfig-controller/internal/runner"
	"github.com/containdk/talos-machineconfig-controller/internal/source"
	"github.com/containdk/talos-machineconfig-controller/internal/talos"
	"github.com/containdk/talos-machineconfig-controller/internal/window"
	"github.com/containdk/talos-machineconfig-controller/pkg/machineconfig"
)

// +kubebuilder:rbac:groups=talos.netic.dk,resources=machineconfigsets;talosclusters,verbs=get;list;watch
// +kubebuilder:rbac:groups=talos.netic.dk,resources=machineconfigsets/status;talosclusters/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=source.toolkit.fluxcd.io,resources=gitrepositories,verbs=get;list;watch
// +kubebuilder:rbac:groups="",namespace=talos-system,resources=secrets,verbs=get;list;watch
// +kubebuilder:rbac:groups="",namespace=talos-system,resources=configmaps,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups=coordination.k8s.io,namespace=talos-system,resources=leases,verbs=get;list;watch;create;update;delete
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups="",resources=pods,verbs=list
// +kubebuilder:rbac:groups="",resources=pods/eviction,verbs=create
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get
// +kubebuilder:rbac:groups=storage.k8s.io,resources=volumeattachments,verbs=list
// +kubebuilder:rbac:groups=tuppr.home-operations.com,resources=talosupgrades;kubernetesupgrades,verbs=get;list;watch

const (
	defaultInterval = 10 * time.Minute
	// waitInterval is the retry for conditions a watch may not announce, such as a source becoming ready.
	waitInterval = 30 * time.Second
	// actionRetryInterval is the retry after a failed action.
	actionRetryInterval = 15 * time.Second
	maxRebootPaths      = 10
	// maxChanges bounds status.nodes[].changes, as the CRD does.
	maxChanges = 32
)

// Condition reasons set by the controller itself. Decide sets the rest.
const (
	ReasonSuspended            = "Suspended"
	ReasonConflictingSet       = "ConflictingSet"
	ReasonClusterNotFound      = "ClusterNotFound"
	ReasonArtifactNotReady     = "ArtifactNotReady"
	ReasonArtifactReady        = "ArtifactReady"
	ReasonSourceNotAllowed     = "SourceNamespaceNotAllowed"
	ReasonFetchFailed          = "FetchFailed"
	ReasonInvalidConfiguration = "InvalidConfiguration"
	ReasonSnapshotNotFound     = "SnapshotNotFound"
	ReasonTalosClientFailed    = "TalosClientFailed"
	reasonBreakGlassApproval   = "BreakGlassApproval"
	reasonActionFailed         = "ActionFailed"
	reasonEtcdForfeited        = "EtcdLeadershipForfeited"
	reasonWaitingForRollout    = "WaitingForRollout"
	eventActionReconcile       = "Reconcile"
)

// MachineConfigSetReconciler applies a source's machine configuration to the nodes of one TalosCluster.
type MachineConfigSetReconciler struct {
	Client client.Client
	// APIReader reads leases past the cache. Defaults to Client.
	APIReader client.Reader
	Recorder  events.EventRecorder

	Fetcher    source.Fetcher
	Snapshots  source.SnapshotStore
	Talos      talos.Factory
	Kubernetes kubernetes.Factory
	// Readers lists the tuppr upgrades of a target cluster. Defaults to
	// NewReaderFactory(APIReader).
	Readers ReaderFactory

	// The pure functions, replaceable in tests. Nil means the real one.
	LoadDir func(fsys fs.FS, dir string) ([]machineconfig.NodeConfig, error)
	Resolve func(tokenized []byte, s machineconfig.Secrets) ([]byte, error)
	// RecoverSecrets defaults to machineconfig.SecretsFromConfig.
	RecoverSecrets func(cfg []byte) ([]byte, error)
	Digest         func(cfg []byte) (string, error)
	Version        func(cfg []byte) (string, error)
	// InstallerImage defaults to machineconfig.InstallerImage.
	InstallerImage func(cfg []byte) (string, error)
	// KubernetesVersions defaults to machineconfig.ReadKubernetesVersions.
	KubernetesVersions func(cfg []byte) (machineconfig.KubernetesVersions, error)
	Compare            func(desired, actual []byte) (diff.Result, error)
	// Intermediate defaults to kubeupgrade.Intermediate.
	Intermediate func(active, desired []byte, components []string) ([]byte, error)
	Decide       func(in rollout.Input) rollout.Decision

	// ControllerNamespace holds the disruption leases.
	ControllerNamespace string
	// ControllerNodeName is the node this controller runs on, from NODE_NAME.
	ControllerNodeName string
	// LeaseDuration defaults to DefaultLeaseDuration.
	LeaseDuration time.Duration
	// Replica is this process among the controller's replicas. Nil means
	// the controller runs alone and never hands a node over.
	Replica *Replica
	// Now defaults to time.Now.
	Now func() time.Time
	// Runner runs installer pulls and installs outside the reconcile.
	// Defaults to a new one with Clock; SetupWithManager adds it to the
	// manager, which stops it with the reconcilers.
	Runner *runner.Runner
	// Clock drives the lease heartbeats of the default Runner. Defaults to
	// the real clock.
	Clock clock.WithTicker
	// Metrics defaults to DefaultMetrics, registered with controller-runtime.
	Metrics *Metrics

	initOnce sync.Once
	clients  clientCache
	leases   *leaseManager
	// operationDone queues a reconcile of a set whose operation returned.
	operationDone chan event.GenericEvent
	// busyRetry defaults to defaultBusyRetry.
	busyRetry time.Duration

	mu sync.Mutex
	// drains holds the last drain step result per node. It is lost on restart,
	// and Decide then simply runs another drain step.
	drains map[nodeKey]kubernetes.DrainResult
	// actionErrors holds a failed action's error until the next reconcile writes it into the node's message.
	actionErrors map[nodeKey]string
	// adopted holds the sets this process has settled after taking
	// leadership. It is lost with the process, which is the point: a new
	// process does not know what the previous one was doing.
	adopted map[types.NamespacedName]bool
}

type nodeKey struct {
	set  types.NamespacedName
	node string
}

func (r *MachineConfigSetReconciler) init() {
	r.initOnce.Do(func() {
		if r.LoadDir == nil {
			r.LoadDir = machineconfig.LoadDir
		}
		if r.Resolve == nil {
			r.Resolve = machineconfig.Resolve
		}
		if r.RecoverSecrets == nil {
			r.RecoverSecrets = machineconfig.SecretsFromConfig
		}
		if r.Digest == nil {
			r.Digest = machineconfig.Digest
		}
		if r.Version == nil {
			r.Version = machineconfig.TalosVersion
		}
		if r.InstallerImage == nil {
			r.InstallerImage = machineconfig.InstallerImage
		}
		if r.KubernetesVersions == nil {
			r.KubernetesVersions = machineconfig.ReadKubernetesVersions
		}
		if r.Compare == nil {
			r.Compare = diff.Compare
		}
		if r.Intermediate == nil {
			r.Intermediate = kubeupgrade.Intermediate
		}
		if r.Decide == nil {
			r.Decide = rollout.Decide
		}
		if r.Now == nil {
			r.Now = time.Now
		}
		if r.Metrics == nil {
			r.Metrics = DefaultMetrics()
		}
		if r.APIReader == nil {
			r.APIReader = r.Client
		}
		if r.Readers == nil {
			r.Readers = NewReaderFactory(r.APIReader)
		}
		if r.LeaseDuration == 0 {
			r.LeaseDuration = DefaultLeaseDuration
		}
		if r.Clock == nil {
			r.Clock = clock.RealClock{}
		}
		if r.busyRetry == 0 {
			r.busyRetry = defaultBusyRetry
		}
		r.operationDone = make(chan event.GenericEvent, 128)
		if r.Runner == nil {
			r.Runner = runner.New(runner.WithClock(r.Clock), runner.WithOnDone(r.queueOperationDone))
		}
		r.leases = &leaseManager{client: r.Client, reader: r.APIReader, namespace: r.ControllerNamespace, duration: r.LeaseDuration, now: r.Now}
		r.drains = map[nodeKey]kubernetes.DrainResult{}
		r.actionErrors = map[nodeKey]string{}
		r.adopted = map[types.NamespacedName]bool{}
	})
}

// conditionError ends a reconcile early with conditions that say why.
type conditionError struct {
	Reason  string
	Message string
	// Source marks a problem with the source, reported in SourceReady.
	Source bool
	// Stalled means nothing changes until an operator or a watched object does.
	Stalled bool
	// Retry is an error to return, so controller-runtime backs off. Nil requeues after RequeueAfter.
	Retry        error
	RequeueAfter time.Duration
}

func (e *conditionError) Error() string { return e.Message }

// desiredState is the desired configuration of this reconcile. Resolved holds
// secrets and lives only in memory.
type desiredState struct {
	Revision string
	Nodes    []machineconfig.NodeConfig
	Resolved map[string][]byte
	Desired  rollout.Desired
	// FromSnapshot is true while an active rollout is pinned to a snapshot.
	FromSnapshot bool
	// Repin is true when an active rollout's snapshot is missing and the source
	// still serves the pinned revision.
	Repin bool
	// Waiting names a newer source revision held back by the active rollout.
	Waiting string
	// Newer is the revision and digest of Waiting, set only while the
	// rollout is paused, for Decide to replace it with.
	Newer rollout.Desired
}

// Reconcile observes one MachineConfigSet, asks rollout.Decide what to do,
// persists the decision, and only then executes its actions.
func (r *MachineConfigSetReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	r.init()
	log := ctrl.LoggerFrom(ctx)

	var set v1alpha1.MachineConfigSet
	if err := r.Client.Get(ctx, req.NamespacedName, &set); err != nil {
		if apierrors.IsNotFound(err) {
			r.forgetSet(req.NamespacedName)
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	base := set.DeepCopy()
	revision := ""
	// The gauges show the status this reconcile computed, whichever way it ends.
	defer func() { r.Metrics.observeSet(&set, revision) }()

	if set.Spec.Suspend {
		set.Status.ObservedGeneration = set.Generation
		setCondition(&set, v1alpha1.ConditionReconciling, metav1.ConditionFalse, ReasonSuspended, "Reconciliation is suspended")
		return ctrl.Result{}, r.patchStatus(ctx, base, &set)
	}

	res, err := r.reconcile(ctx, &set, &revision)
	if ce, ok := errors.AsType[*conditionError](err); ok {
		log.Info("reconcile blocked", "reason", ce.Reason, "message", ce.Message)
		applyConditionError(&set, ce)
		if perr := r.patchStatus(ctx, base, &set); perr != nil {
			return ctrl.Result{}, perr
		}
		r.stalledEvent(base, &set, ce)
		if ce.Retry != nil {
			return ctrl.Result{}, ce.Retry
		}
		return ctrl.Result{RequeueAfter: ce.RequeueAfter}, nil
	}
	return res, err
}

// reconcile does the work of Reconcile. It reports the source revision it
// worked on in revision, for the metrics.
func (r *MachineConfigSetReconciler) reconcile(ctx context.Context, set *v1alpha1.MachineConfigSet, revision *string) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx)
	setKey := client.ObjectKeyFromObject(set)
	if err := r.recordOperations(ctx, set); err != nil {
		return ctrl.Result{}, err
	}
	interval := set.Spec.Interval.Duration
	if interval <= 0 {
		interval = defaultInterval
	}

	if winner, err := r.olderSet(ctx, set); err != nil {
		return ctrl.Result{}, err
	} else if winner != "" {
		return ctrl.Result{}, &conditionError{
			Reason:       ReasonConflictingSet,
			Message:      fmt.Sprintf("MachineConfigSet %s already targets TalosCluster %s", winner, set.Spec.ClusterRef.Name),
			Stalled:      true,
			RequeueAfter: interval,
		}
	}

	var tc v1alpha1.TalosCluster
	tcKey := types.NamespacedName{Namespace: set.Namespace, Name: set.Spec.ClusterRef.Name}
	if err := r.Client.Get(ctx, tcKey, &tc); err != nil {
		if apierrors.IsNotFound(err) {
			r.clients.forget(tcKey)
			return ctrl.Result{}, &conditionError{
				Reason:       ReasonClusterNotFound,
				Message:      fmt.Sprintf("TalosCluster %s not found", tcKey.Name),
				Stalled:      true,
				RequeueAfter: waitInterval,
			}
		}
		return ctrl.Result{}, err
	}

	creds, err := loadCredentials(ctx, r.Client, &tc, true)
	if ce, ok := errors.AsType[*credentialError](err); ok {
		return ctrl.Result{}, &conditionError{Reason: ce.Reason, Message: ce.Message, Stalled: true, RequeueAfter: waitInterval}
	} else if err != nil {
		return ctrl.Result{}, err
	}

	ds, err := r.desiredState(ctx, set, r.clusterSecrets(set, &tc, creds))
	if err != nil {
		return ctrl.Result{}, err
	}
	*revision = ds.Revision

	obs, err := r.observe(ctx, set, &tc, creds, ds)
	if err != nil {
		return ctrl.Result{}, err
	}

	approved, breakGlass := approval(set, ds.Desired.Digest)
	resume := set.Annotations[v1alpha1.AnnotationResume]
	budget := int(tc.Spec.DisruptionBudget.MaxUnavailable)
	if budget < 1 {
		budget = 1
	}
	prevSnapshot := ""
	if set.Status.Rollout != nil {
		prevSnapshot = set.Status.Rollout.SnapshotName
	}

	// An invalid window is passed on rather than ending the reconcile: drift
	// is still reported and live changes still apply, but no disruptive
	// operation starts.
	sched, werr := window.Compile(set.Spec.Rollout.Window)
	windowErr := ""
	if werr != nil {
		windowErr = werr.Error()
	}

	decision := r.Decide(rollout.Input{
		Now:             r.Now(),
		Policy:          set.Spec.Rollout,
		Budget:          budget,
		Mode:            set.Spec.Mode,
		ApprovedDigest:  approved.Digest,
		ApprovalID:      approved.ID,
		ResumeRequested: resume != "" && resume != set.Status.LastHandledResume,
		Held:            heldNodes(set),
		Window:          sched,
		WindowError:     windowErr,
		Status:          withoutOwnConditions(set.Status),
		Desired:         ds.Desired,
		Newer:           ds.Newer,
		Nodes:           obs.Nodes,
		Cluster:         obs.Cluster,
		InFlight:        r.inFlight(set),
		Replica:         r.replicaInput(ctx, set, obs.Cluster.ControllerNode),
	})

	actions := decision.Actions
	pins := slices.ContainsFunc(actions, func(a rollout.Action) bool { return a.Type == rollout.ActionPin })
	if ds.Repin && !pins {
		actions = append([]rollout.Action{{Type: rollout.ActionPin}}, actions...)
		pins = true
	}

	base := set.DeepCopy()
	set.Status = decision.Status
	set.Status.ObservedGeneration = set.Generation
	set.Status.LastHandledResume = resume
	sourceMsg := fmt.Sprintf("Revision %s", ds.Revision)
	sourceReason := ReasonArtifactReady
	if ds.Waiting != "" {
		sourceMsg = fmt.Sprintf("Revision %s waits for the active rollout of %s to finish", ds.Waiting, ds.Revision)
		sourceReason = reasonWaitingForRollout
	}
	setCondition(set, v1alpha1.ConditionSourceReady, metav1.ConditionTrue, sourceReason, sourceMsg)
	r.annotateNodes(setKey, set, obs)
	r.annotateOperations(setKey, set)
	if pins && set.Status.Rollout != nil {
		// The name is recorded before Save runs. After a crash between the two,
		// Load reports it missing and the snapshot is re-pinned from the same revision.
		if name, err := source.SnapshotName(set.Name, ds.Desired.Digest); err == nil {
			set.Status.Rollout.SnapshotName = name
		}
	}

	if err := r.patchStatus(ctx, base, set); err != nil {
		return ctrl.Result{}, err
	}
	if decision.Adopted {
		r.mu.Lock()
		r.adopted[setKey] = true
		r.mu.Unlock()
	}
	r.Metrics.reconciled(set, r.Now())

	if breakGlass {
		r.event(set, true, reasonBreakGlassApproval, "break-glass approval used for digest "+approved.Digest+approvalIDText(approved.ID))
	}
	for _, e := range decision.Events {
		r.event(set, e.Warning, e.Reason, e.Message)
	}

	run := &actionRun{r: r, set: set, setKey: setKey, cluster: &tc, ds: ds, obs: obs, prevSnapshot: prevSnapshot}
	for _, a := range actions {
		log.Info("executing action", "action", a.Type, "node", a.Node)
		err := r.executeMeasured(ctx, run, a)
		if errors.Is(err, errStarted) {
			// The result is recorded by the reconcile after it returns.
			continue
		}
		if err != nil {
			msg := fmt.Sprintf("%s failed: %v", a.Type, err)
			if a.Node != "" {
				msg = fmt.Sprintf("%s on %s failed: %v", a.Type, a.Node, err)
			}
			log.Error(err, "action failed", "action", a.Type, "node", a.Node)
			r.event(set, true, reasonActionFailed, msg)
			if a.Type == rollout.ActionPullInstaller {
				// Recorded on the node's upgrade status; the next node's
				// pull still runs, so every failing node is reported.
				continue
			}
			if a.Node != "" {
				r.mu.Lock()
				r.actionErrors[nodeKey{setKey, a.Node}] = msg
				r.mu.Unlock()
				if tracked(a.Type) {
					// A rejection is the node refusing the bytes; anything else
					// is transport and is retried by Decide.
					r.recordAction(ctx, set, a.Node, false, msg, errors.Is(err, talos.ErrRejected) || errors.Is(err, talos.ErrUpgradeFailed))
				}
			}
			return ctrl.Result{RequeueAfter: actionRetryInterval}, nil
		}
		if tracked(a.Type) {
			r.recordAction(ctx, set, a.Node, true, "", false)
		}
	}

	if decision.RequeueAfter > 0 {
		return ctrl.Result{RequeueAfter: decision.RequeueAfter}, nil
	}
	return ctrl.Result{RequeueAfter: interval}, nil
}

// desiredState loads the desired configuration: the pinned snapshot while a
// rollout is active, the source otherwise. A missing snapshot is re-pinned only
// from the same revision; it never falls back to a newer one.
func (r *MachineConfigSetReconciler) desiredState(ctx context.Context, set *v1alpha1.MachineConfigSet, secrets *clusterSecrets) (*desiredState, error) {
	ds := &desiredState{}
	ro := set.Status.Rollout
	active := ro != nil && ro.Phase != v1alpha1.RolloutCompleted

	if active && ro.SnapshotName != "" {
		snap, err := r.Snapshots.Load(ctx, set.Namespace, ro.SnapshotName)
		switch {
		case err == nil:
			ds.Revision, ds.Nodes, ds.FromSnapshot = snap.Revision, snap.Nodes, true
			if rev := r.sourceRevision(ctx, set); rev != "" && rev != snap.Revision {
				ds.Waiting = rev
				if ro.Phase == v1alpha1.RolloutPaused {
					ds.Newer = r.newerDesired(ctx, set, secrets)
				}
			}
			return r.resolve(ctx, ds, secrets)
		case !errors.Is(err, source.ErrSnapshotNotFound):
			return nil, fmt.Errorf("loading snapshot %s: %w", ro.SnapshotName, err)
		}
	}

	art, err := r.Fetcher.Fetch(ctx, set.Spec.SourceRef, set.Namespace, set.Spec.Path)
	if active && (err != nil || art.Revision != ro.Revision) {
		// The snapshot is gone, or was never saved, and the source no longer
		// serves the pinned revision. Continuing would roll out another one.
		return nil, &conditionError{
			Reason:       ReasonSnapshotNotFound,
			Message:      fmt.Sprintf("The snapshot of the rollout of %s is missing and the source no longer serves that revision; the rollout is paused", ro.Revision),
			Stalled:      true,
			RequeueAfter: defaultInterval,
		}
	}
	if err != nil {
		return nil, fetchError(err)
	}
	nodes, err := r.LoadDir(art.FS, ".")
	if err != nil {
		return nil, &conditionError{
			Reason:       ReasonInvalidConfiguration,
			Message:      fmt.Sprintf("Revision %s: %v", art.Revision, err),
			Source:       true,
			Stalled:      true,
			RequeueAfter: defaultInterval,
		}
	}
	ds.Revision, ds.Nodes, ds.Repin = art.Revision, nodes, active
	return r.resolve(ctx, ds, secrets)
}

// newerDesired loads the source's revision while a paused rollout is pinned
// to an older one, so Decide can replace the rollout with it. A revision
// that cannot be loaded or resolved is left waiting: it must never stop the
// pinned rollout's reconcile.
func (r *MachineConfigSetReconciler) newerDesired(ctx context.Context, set *v1alpha1.MachineConfigSet, secrets *clusterSecrets) rollout.Desired {
	log := ctrl.LoggerFrom(ctx)
	art, err := r.Fetcher.Fetch(ctx, set.Spec.SourceRef, set.Namespace, set.Spec.Path)
	if err != nil {
		log.Info("the newer revision cannot replace the paused rollout", "reason", err.Error())
		return rollout.Desired{}
	}
	nodes, err := r.LoadDir(art.FS, ".")
	if err != nil {
		log.Info("the newer revision cannot replace the paused rollout", "revision", art.Revision, "reason", err.Error())
		return rollout.Desired{}
	}
	newer, err := r.resolve(ctx, &desiredState{Revision: art.Revision, Nodes: nodes}, secrets)
	if err != nil {
		log.Info("the newer revision cannot replace the paused rollout", "revision", art.Revision, "reason", err.Error())
		return rollout.Desired{}
	}
	return rollout.Desired{Revision: newer.Desired.Revision, Digest: newer.Desired.Digest}
}

// resolve resolves every node's configuration and computes the digests.
func (r *MachineConfigSetReconciler) resolve(ctx context.Context, ds *desiredState, cs *clusterSecrets) (*desiredState, error) {
	secrets, err := cs.forNodes(ctx, ds.Nodes)
	if err != nil {
		return nil, err
	}
	ds.Resolved = make(map[string][]byte, len(ds.Nodes))
	ds.Desired = rollout.Desired{Revision: ds.Revision}
	for _, n := range ds.Nodes {
		resolved, err := r.Resolve(n.Tokenized, secrets)
		if err != nil {
			return nil, invalidConfig(ds.Revision, n.Node.Name, err)
		}
		digest, err := r.Digest(resolved)
		if err != nil {
			return nil, invalidConfig(ds.Revision, n.Node.Name, err)
		}
		version, err := r.Version(resolved)
		if err != nil {
			return nil, invalidConfig(ds.Revision, n.Node.Name, err)
		}
		kv, err := r.KubernetesVersions(resolved)
		if err != nil {
			return nil, invalidConfig(ds.Revision, n.Node.Name, err)
		}
		installer, err := r.InstallerImage(resolved)
		if err != nil {
			return nil, invalidConfig(ds.Revision, n.Node.Name, err)
		}
		ds.Resolved[n.Node.Name] = resolved
		ds.Desired.Nodes = append(ds.Desired.Nodes, rollout.DesiredNode{
			Name:         n.Node.Name,
			Address:      n.Node.Address,
			Role:         string(n.Node.Role),
			Digest:       digest,
			TalosVersion: version,
			Installer:    installer,
			Kubernetes:   componentVersions(kv),
		})
	}
	ds.Desired.Digest = RolloutDigest(ds.Desired.Nodes)
	return ds, nil
}

// componentVersions lists the components whose image the configuration names.
func componentVersions(kv machineconfig.KubernetesVersions) []rollout.ComponentVersion {
	var out []rollout.ComponentVersion
	for _, cv := range []rollout.ComponentVersion{
		{Component: rollout.ComponentKubelet, Version: kv.Kubelet},
		{Component: rollout.ComponentAPIServer, Version: kv.APIServer},
		{Component: rollout.ComponentControllerManager, Version: kv.ControllerManager},
		{Component: rollout.ComponentScheduler, Version: kv.Scheduler},
	} {
		if cv.Version != "" {
			out = append(out, cv)
		}
	}
	return out
}

func fetchError(err error) error {
	switch {
	case errors.Is(err, source.ErrNotReady):
		return &conditionError{Reason: ReasonArtifactNotReady, Message: err.Error(), Source: true, RequeueAfter: waitInterval}
	case errors.Is(err, source.ErrNamespaceNotAllowed):
		return &conditionError{Reason: ReasonSourceNotAllowed, Message: err.Error(), Source: true, Stalled: true, RequeueAfter: defaultInterval}
	default:
		return &conditionError{Reason: ReasonFetchFailed, Message: err.Error(), Source: true, Retry: err}
	}
}

func invalidConfig(revision, node string, err error) error {
	return &conditionError{
		Reason:       ReasonInvalidConfiguration,
		Message:      fmt.Sprintf("Revision %s, node %s: %v", revision, node, err),
		Stalled:      true,
		RequeueAfter: defaultInterval,
	}
}

// RolloutDigest is sha256 over the sorted lines "name\x00digest\n" of the nodes.
func RolloutDigest(nodes []rollout.DesiredNode) string {
	lines := make([]string, 0, len(nodes))
	for _, n := range nodes {
		lines = append(lines, n.Name+"\x00"+n.Digest+"\n")
	}
	sort.Strings(lines)
	h := sha256.New()
	for _, l := range lines {
		h.Write([]byte(l))
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// sourceRevision returns the GitRepository's current artifact revision, or "".
// It reads the object rather than the Fetcher so a pinned rollout downloads nothing.
func (r *MachineConfigSetReconciler) sourceRevision(ctx context.Context, set *v1alpha1.MachineConfigSet) string {
	var repo sourcev1.GitRepository
	ns := set.Spec.SourceRef.Namespace
	if ns == "" {
		ns = set.Namespace
	}
	if err := r.Client.Get(ctx, types.NamespacedName{Namespace: ns, Name: set.Spec.SourceRef.Name}, &repo); err != nil {
		return ""
	}
	if a := repo.GetArtifact(); a != nil {
		return a.Revision
	}
	return ""
}

// approval returns the approval in effect and whether it came from the
// break-glass annotation. The annotation wins only when it names the current
// digest and differs from the spec, so it can give a run a new ID without
// waiting for a merge.
func approval(set *v1alpha1.MachineConfigSet, current string) (v1alpha1.RebootApproval, bool) {
	var spec v1alpha1.RebootApproval
	if a := set.Spec.Rollout.ApprovedReboot; a != nil {
		spec = *a
	}
	digest, id, _ := strings.Cut(set.Annotations[v1alpha1.AnnotationApproveReboot], "/")
	ann := v1alpha1.RebootApproval{Digest: strings.TrimSpace(digest), ID: strings.TrimSpace(id)}
	if ann.Digest != current || ann == spec || (ann.ID != "" && !idPattern.MatchString(ann.ID)) {
		return spec, false
	}
	return ann, true
}

// heldNodes maps each node held out of rollouts to where the hold was set.
// The annotation adds to the spec, so a hold can be set without waiting for a
// merge and is never lifted by one.
func heldNodes(set *v1alpha1.MachineConfigSet) map[string]string {
	held := map[string]string{}
	for _, name := range set.Spec.Rollout.HeldNodes {
		held[name] = "spec.rollout.heldNodes"
	}
	for name := range strings.SplitSeq(set.Annotations[v1alpha1.AnnotationHoldNodes], ",") {
		name = strings.TrimSpace(name)
		if _, ok := held[name]; name != "" && !ok {
			held[name] = "the " + v1alpha1.AnnotationHoldNodes + " annotation"
		}
	}
	return held
}

// olderSet returns the name of an older MachineConfigSet targeting the same
// TalosCluster, or "". The oldest set by creation time, then name, wins.
func (r *MachineConfigSetReconciler) olderSet(ctx context.Context, set *v1alpha1.MachineConfigSet) (string, error) {
	var list v1alpha1.MachineConfigSetList
	if err := r.Client.List(ctx, &list, client.InNamespace(set.Namespace)); err != nil {
		return "", err
	}
	for i := range list.Items {
		o := &list.Items[i]
		if o.Name == set.Name || o.Spec.ClusterRef.Name != set.Spec.ClusterRef.Name || o.DeletionTimestamp != nil {
			continue
		}
		ot, st := o.CreationTimestamp.Time, set.CreationTimestamp.Time
		if ot.Before(st) || (ot.Equal(st) && o.Name < set.Name) {
			return o.Name, nil
		}
	}
	return "", nil
}

// annotateNodes adds errors from observation and from the previous reconcile's
// actions to the node status Decide returned. A failed action wins over
// Decide's message, since it is what the operator has to look at.
func (r *MachineConfigSetReconciler) annotateNodes(setKey types.NamespacedName, set *v1alpha1.MachineConfigSet, obs *observation) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range set.Status.Nodes {
		n := &set.Status.Nodes[i]
		key := nodeKey{setKey, n.Name}
		if msg, ok := r.actionErrors[key]; ok {
			delete(r.actionErrors, key)
			n.Message = truncate(msg, 512)
			continue
		}
		if msg, ok := obs.Notes[n.Name]; ok && n.Message == "" {
			n.Message = truncate(msg, 512)
		}
	}
}

func (r *MachineConfigSetReconciler) forgetSet(key types.NamespacedName) {
	r.Runner.CancelSet(key)
	r.Metrics.forget(key)
	r.mu.Lock()
	defer r.mu.Unlock()
	for k := range r.drains {
		if k.set == key {
			delete(r.drains, k)
		}
	}
	for k := range r.actionErrors {
		if k.set == key {
			delete(r.actionErrors, k)
		}
	}
	delete(r.adopted, key)
}

// tracked reports whether an action is recorded in the node's LastAction.
func tracked(t rollout.ActionType) bool {
	switch t {
	case rollout.ActionDryRun, rollout.ActionApplyTry, rollout.ActionCommit, rollout.ActionApplyStaged, rollout.ActionUpgrade, rollout.ActionReboot:
		return true
	}
	return false
}

// recordAction persists the outcome of the node's LastAction. It is best
// effort: if the patch fails, Decide still recovers from observation, and only
// the faster path for an acknowledged reboot is lost.
func (r *MachineConfigSetReconciler) recordAction(ctx context.Context, set *v1alpha1.MachineConfigSet, node string, ack bool, msg string, rejected bool) {
	base := set.DeepCopy()
	changed := false
	for i := range set.Status.Nodes {
		n := &set.Status.Nodes[i]
		if n.Name != node || n.LastAction == nil {
			continue
		}
		la := *n.LastAction
		la.Acknowledged = ack
		la.Error = truncate(msg, 256)
		la.Rejected = rejected
		n.LastAction = &la
		changed = true
	}
	if !changed {
		return
	}
	if err := r.patchStatus(ctx, base, set); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "recording the action outcome", "node", node)
	}
}

// recordPull persists the outcome of an installer pull in the node's upgrade
// status. Best effort like recordAction: a lost outcome is pulled again.
func (r *MachineConfigSetReconciler) recordPull(ctx context.Context, set *v1alpha1.MachineConfigSet, node string, pullErr error) {
	base := set.DeepCopy()
	changed := false
	for i := range set.Status.Nodes {
		n := &set.Status.Nodes[i]
		if n.Name != node || n.Upgrade == nil {
			continue
		}
		n.Upgrade.Pulled = pullErr == nil
		n.Upgrade.PullError = ""
		if pullErr != nil {
			n.Upgrade.PullError = truncate(pullErr.Error(), 256)
		}
		changed = true
	}
	if !changed {
		return
	}
	if err := r.patchStatus(ctx, base, set); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "recording the installer pull", "node", node)
	}
}

func (r *MachineConfigSetReconciler) patchStatus(ctx context.Context, base, set *v1alpha1.MachineConfigSet) error {
	return r.Client.Status().Patch(ctx, set, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
}

func (r *MachineConfigSetReconciler) event(set *v1alpha1.MachineConfigSet, warning bool, reason, msg string) {
	if r.Recorder == nil {
		return
	}
	t := "Normal"
	if warning {
		t = "Warning"
	}
	r.Recorder.Eventf(set, nil, t, reason, eventActionReconcile, "%s", msg)
}

// executeMeasured executes one action and records its count and duration.
// An action handed to the operation runner is recorded when its call
// returns, by start, not here.
func (r *MachineConfigSetReconciler) executeMeasured(ctx context.Context, run *actionRun, a rollout.Action) error {
	start := time.Now()
	err := run.execute(ctx, a)
	if !errors.Is(err, errStarted) {
		r.Metrics.action(run.cluster.Name, a.Type, time.Since(start), err)
	}
	return err
}

// stalledEvent raises a warning event when an early exit stalls the set for a
// reason it was not stalled for before. A stall that Decide reports raises
// its own event; this covers the ones Decide never sees, such as a missing
// snapshot that pauses an active rollout.
func (r *MachineConfigSetReconciler) stalledEvent(before, after *v1alpha1.MachineConfigSet, ce *conditionError) {
	if !ce.Stalled {
		return
	}
	if c := meta.FindStatusCondition(before.Status.Conditions, v1alpha1.ConditionStalled); c != nil &&
		c.Status == metav1.ConditionTrue && c.Reason == ce.Reason {
		return
	}
	r.event(after, true, ce.Reason, ce.Message)
}

// ownReasons are the reasons of conditions this file sets on an early exit.
// They are dropped before Decide, which owns the conditions once a reconcile gets that far.
var ownReasons = map[string]bool{
	ReasonConflictingSet: true, ReasonClusterNotFound: true, ReasonArtifactNotReady: true,
	ReasonSourceNotAllowed: true, ReasonFetchFailed: true, ReasonInvalidConfiguration: true,
	ReasonSnapshotNotFound: true, ReasonTalosClientFailed: true, ReasonSuspended: true,
	ReasonTalosSecretsUnavailable: true, reasonSecretNotFound: true, reasonSecretInvalid: true,
}

func withoutOwnConditions(st v1alpha1.MachineConfigSetStatus) v1alpha1.MachineConfigSetStatus {
	out := *st.DeepCopy()
	out.Conditions = slices.DeleteFunc(out.Conditions, func(c metav1.Condition) bool {
		return c.Type != v1alpha1.ConditionSourceReady && ownReasons[c.Reason]
	})
	return out
}

func applyConditionError(set *v1alpha1.MachineConfigSet, ce *conditionError) {
	set.Status.ObservedGeneration = set.Generation
	if ce.Source {
		setCondition(set, v1alpha1.ConditionSourceReady, metav1.ConditionFalse, ce.Reason, ce.Message)
	}
	setCondition(set, v1alpha1.ConditionReady, metav1.ConditionFalse, ce.Reason, ce.Message)
	if ce.Stalled {
		setCondition(set, v1alpha1.ConditionStalled, metav1.ConditionTrue, ce.Reason, ce.Message)
		setCondition(set, v1alpha1.ConditionReconciling, metav1.ConditionFalse, ce.Reason, ce.Message)
	} else {
		meta.RemoveStatusCondition(&set.Status.Conditions, v1alpha1.ConditionStalled)
		setCondition(set, v1alpha1.ConditionReconciling, metav1.ConditionTrue, ce.Reason, ce.Message)
	}
}

func setCondition(set *v1alpha1.MachineConfigSet, t string, s metav1.ConditionStatus, reason, msg string) {
	meta.SetStatusCondition(&set.Status.Conditions, metav1.Condition{
		Type:               t,
		Status:             s,
		Reason:             reason,
		Message:            truncate(msg, 1024),
		ObservedGeneration: set.Generation,
	})
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "")
}
