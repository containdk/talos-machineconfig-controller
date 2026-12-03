package controller

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
	"github.com/containdk/talos-machineconfig-controller/internal/rollout"
	"github.com/containdk/talos-machineconfig-controller/internal/talos"
)

// Label names. The set's namespace and the TalosCluster are not called
// namespace and cluster: Prometheus targets and external labels commonly use
// those names, and a clash renames or drops the controller's own label.
const (
	labelSetNamespace = "set_namespace"
	labelSet          = "set"
	labelCluster      = "talos_cluster"
	labelPhase        = "phase"
	labelReason       = "reason"
	labelNode         = "node"
	labelAction       = "action"
	labelResult       = "result"
	labelMethod       = "method"
	labelError        = "error"
	labelMode         = "mode"
	labelRevision     = "revision"
	labelApplied      = "applied_revision"
)

// Values of the result label of the action metrics.
const (
	resultSuccess  = "success"
	resultError    = "error"
	resultRejected = "rejected"
)

// Values of the error label of the Talos API metric.
const (
	talosErrUnreachable = "unreachable"
	talosErrRejected    = "rejected"
	talosErrOther       = "other"
)

// rolloutPhaseNone is the rollout phase label of a set that never started a rollout.
const rolloutPhaseNone = "None"

// reasonOther stands in for a stall reason outside the documented set, so a
// new reason in the code cannot add series nobody alerts on.
const reasonOther = "Other"

var rolloutPhases = []string{
	rolloutPhaseNone,
	string(v1alpha1.RolloutProgressing),
	string(v1alpha1.RolloutAwaitingApproval),
	string(v1alpha1.RolloutPaused),
	string(v1alpha1.RolloutFailed),
	string(v1alpha1.RolloutCompleted),
}

// nodePhaseUnknown counts nodes whose status has no phase yet.
const nodePhaseUnknown = "Unknown"

var nodePhases = []v1alpha1.NodePhase{
	v1alpha1.NodeInSync, v1alpha1.NodePending, v1alpha1.NodePreflight, v1alpha1.NodeAwaitingApproval,
	v1alpha1.NodeApplying, v1alpha1.NodeCommitting, v1alpha1.NodeOutOfSync, v1alpha1.NodeDraining,
	v1alpha1.NodeStaging, v1alpha1.NodeUpgrading, v1alpha1.NodeRebooting, v1alpha1.NodeRecovering,
	v1alpha1.NodeVerifying, v1alpha1.NodeCompleted, v1alpha1.NodePaused, v1alpha1.NodeFailed,
	v1alpha1.NodeAwaitingNode, v1alpha1.NodeHeld, v1alpha1.NodeMaintenance,
}

// stallReasons is the bounded value set of the reason label of the stalled
// metric. docs/metrics.md lists it; keep the two in step.
var stallReasons = map[string]bool{
	rollout.ReasonNodeFailed: true, rollout.ReasonDiffOnly: true,
	rollout.ReasonRebootDisabled: true, rollout.ReasonControllerNode: true,
	rollout.ReasonSingleControlPlane: true, rollout.ReasonEtcdQuorum: true,
	rollout.ReasonDigestMismatch: true, rollout.ReasonDryRunRejected: true,
	rollout.ReasonConfigRejected: true, rollout.ReasonKubernetesDowngrade: true,
	rollout.ReasonTalosDowngrade: true, rollout.ReasonInstallerPull: true,
	rollout.ReasonInstallerNotPinned: true, rollout.ReasonUnsupportedVersionStep: true,
	rollout.ReasonUnsupportedKubernetes: true, rollout.ReasonKubernetesVersionSkip: true,
	rollout.ReasonKubernetesWithTalos: true, rollout.ReasonIntermediateConfig: true,
	rollout.ReasonApprovalRecord: true, rollout.ReasonWindowInvalid: true,
	rollout.ReasonWindowTooShort: true, rollout.ReasonHandoverUnverified: true,
	rollout.ReasonTakeoverUnverified: true, rollout.ReasonKubernetesAPIOutage: true,
	ReasonConflictingSet: true, ReasonClusterNotFound: true, ReasonSourceNotAllowed: true,
	ReasonInvalidConfiguration: true, ReasonSnapshotNotFound: true,
	reasonSecretNotFound: true, reasonSecretInvalid: true,
}

// disruptivePhases are the node phases in which the controller takes a node
// out of service on purpose: cordoned, drained, rebooting or coming back.
var disruptivePhases = map[v1alpha1.NodePhase]bool{
	v1alpha1.NodeDraining:   true,
	v1alpha1.NodeStaging:    true,
	v1alpha1.NodeUpgrading:  true,
	v1alpha1.NodeRebooting:  true,
	v1alpha1.NodeRecovering: true,
}

// Metrics holds the controller's Prometheus collectors.
type Metrics struct {
	info             *prometheus.GaugeVec
	suspended        *prometheus.GaugeVec
	rolloutPhase     *prometheus.GaugeVec
	nodes            *prometheus.GaugeVec
	nodesOutOfSync   *prometheus.GaugeVec
	stalled          *prometheus.GaugeVec
	approvalRequired *prometheus.GaugeVec
	sourceReady      *prometheus.GaugeVec
	lastSuccess      *prometheus.GaugeVec
	nodeDisrupted    *prometheus.GaugeVec
	actions          *prometheus.CounterVec
	actionDuration   *prometheus.HistogramVec
	talosRequests    *prometheus.CounterVec
	talosErrors      *prometheus.CounterVec
}

// NewMetrics creates the collectors and registers them with reg.
func NewMetrics(reg prometheus.Registerer) *Metrics {
	set := []string{labelSetNamespace, labelSet, labelCluster}
	with := func(extra ...string) []string { return append(append([]string{}, set...), extra...) }
	gauge := func(name, help string, labels []string) *prometheus.GaugeVec {
		return prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "talos_machineconfig_" + name, Help: help}, labels)
	}
	m := &Metrics{
		info: gauge("set_info",
			"Always 1. Labels carry the set's mode, the source revision of the last reconcile and the last applied revision.",
			with(labelMode, labelRevision, labelApplied)),
		suspended: gauge("set_suspended",
			"1 while spec.suspend is true.", set),
		rolloutPhase: gauge("rollout_phase",
			"1 for the phase of the set's active or last rollout, 0 for the others. None means no rollout yet.",
			with(labelPhase)),
		nodes: gauge("nodes",
			"Number of the set's nodes in each node phase.", with(labelPhase)),
		nodesOutOfSync: gauge("nodes_out_of_sync",
			"Number of the set's nodes that do not run the desired configuration: every phase but InSync and Completed.", set),
		stalled: gauge("stalled",
			"1 while the Stalled condition is True, with its reason. Absent otherwise.", with(labelReason)),
		approvalRequired: gauge("approval_required",
			"1 while the ApprovalRequired condition is True: the rollout waits for an approval of its digest.", set),
		sourceReady: gauge("source_ready",
			"1 while the SourceReady condition is True, 0 otherwise.", set),
		lastSuccess: gauge("last_reconcile_success_timestamp_seconds",
			"Unix time of the last reconcile that observed the nodes, decided and persisted status.", set),
		nodeDisrupted: gauge("node_disrupted",
			"1 while the controller drains, stages, upgrades, reboots or recovers the node. Absent otherwise.",
			with(labelNode)),
		actions: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "talos_machineconfig_actions_total",
			Help: "Actions the controller executed, by action type and result.",
		}, []string{labelCluster, labelAction, labelResult}),
		actionDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "talos_machineconfig_action_duration_seconds",
			Help:    "Duration of the actions the controller executed, by action type and result.",
			Buckets: []float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300},
		}, []string{labelCluster, labelAction, labelResult}),
		talosRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "talos_machineconfig_talos_api_requests_total",
			Help: "Talos API calls the controller made, by method.",
		}, []string{labelCluster, labelMethod}),
		talosErrors: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "talos_machineconfig_talos_api_errors_total",
			Help: "Talos API calls that returned an error, by method and kind of error.",
		}, []string{labelCluster, labelMethod, labelError}),
	}
	reg.MustRegister(m.info, m.suspended, m.rolloutPhase, m.nodes, m.nodesOutOfSync, m.stalled,
		m.approvalRequired, m.sourceReady, m.lastSuccess, m.nodeDisrupted,
		m.actions, m.actionDuration, m.talosRequests, m.talosErrors)
	return m
}

var (
	defaultMetricsOnce sync.Once
	defaultMetrics     *Metrics
)

// DefaultMetrics returns the collectors registered with controller-runtime's
// registry, which the manager serves on its metrics endpoint.
func DefaultMetrics() *Metrics {
	defaultMetricsOnce.Do(func() { defaultMetrics = NewMetrics(ctrlmetrics.Registry) })
	return defaultMetrics
}

func setLabels(key types.NamespacedName, cluster string) prometheus.Labels {
	return prometheus.Labels{labelSetNamespace: key.Namespace, labelSet: key.Name, labelCluster: cluster}
}

func merge(l prometheus.Labels, k, v string) prometheus.Labels {
	out := make(prometheus.Labels, len(l)+1)
	for lk, lv := range l {
		out[lk] = lv
	}
	out[k] = v
	return out
}

// partial matches every series of one set, whatever its cluster.
func partial(key types.NamespacedName) prometheus.Labels {
	return prometheus.Labels{labelSetNamespace: key.Namespace, labelSet: key.Name}
}

// observeSet sets the per-set gauges from the status the reconcile computed.
// It is called once per reconcile, after the decision, so it reads status
// only and adds nothing to the rollout logic.
func (m *Metrics) observeSet(set *v1alpha1.MachineConfigSet, revision string) {
	key := types.NamespacedName{Namespace: set.Namespace, Name: set.Name}
	l := setLabels(key, set.Spec.ClusterRef.Name)
	st := &set.Status

	// Series whose label values change are replaced, not accumulated.
	m.info.DeletePartialMatch(partial(key))
	m.stalled.DeletePartialMatch(partial(key))
	m.nodeDisrupted.DeletePartialMatch(partial(key))
	for _, v := range []*prometheus.GaugeVec{m.suspended, m.rolloutPhase, m.nodes, m.nodesOutOfSync, m.approvalRequired, m.sourceReady} {
		// A set moved to another cluster leaves no series under the old one.
		v.DeletePartialMatch(prometheus.Labels{labelSetNamespace: key.Namespace, labelSet: key.Name, labelCluster: ""})
	}

	mode := string(set.Spec.Mode)
	if mode == "" {
		mode = string(v1alpha1.ModeDiffOnly)
	}
	if revision == "" && st.Rollout != nil {
		revision = st.Rollout.Revision
	}
	m.info.With(merge(merge(merge(l, labelMode, mode), labelRevision, revision), labelApplied, st.LastAppliedRevision)).Set(1)
	m.suspended.With(l).Set(boolValue(set.Spec.Suspend))

	phase := rolloutPhaseNone
	if st.Rollout != nil {
		phase = string(st.Rollout.Phase)
	}
	for _, p := range rolloutPhases {
		m.rolloutPhase.With(merge(l, labelPhase, p)).Set(boolValue(p == phase))
	}

	counts := map[string]int{}
	outOfSync := 0
	for _, n := range st.Nodes {
		p := string(n.Phase)
		if p == "" {
			p = nodePhaseUnknown
		}
		counts[p]++
		if n.Phase != v1alpha1.NodeInSync && n.Phase != v1alpha1.NodeCompleted {
			outOfSync++
		}
		if disrupting(n) {
			m.nodeDisrupted.With(merge(l, labelNode, n.Name)).Set(1)
		}
	}
	for _, p := range nodePhases {
		m.nodes.With(merge(l, labelPhase, string(p))).Set(float64(counts[string(p)]))
	}
	m.nodes.With(merge(l, labelPhase, nodePhaseUnknown)).Set(float64(counts[nodePhaseUnknown]))
	m.nodesOutOfSync.With(l).Set(float64(outOfSync))

	if c := meta.FindStatusCondition(st.Conditions, v1alpha1.ConditionStalled); c != nil && c.Status == metav1.ConditionTrue {
		reason := c.Reason
		if !stallReasons[reason] {
			reason = reasonOther
		}
		m.stalled.With(merge(l, labelReason, reason)).Set(1)
	}
	m.approvalRequired.With(l).Set(boolValue(meta.IsStatusConditionTrue(st.Conditions, v1alpha1.ConditionApprovalRequired)))
	m.sourceReady.With(l).Set(boolValue(meta.IsStatusConditionTrue(st.Conditions, v1alpha1.ConditionSourceReady)))
}

// disrupting reports whether the controller has the node out of service on
// purpose. Verifying counts only after a reboot this rollout issued, while
// the node may still be settling. A Failed or Paused node does not count: a
// node that stays down then is what alerts are for. An install still running
// counts whatever the phase, since it may end in a reboot of the drained
// node; a pull does not, as it runs on a node in service.
func disrupting(n v1alpha1.NodeStatus) bool {
	if disruptivePhases[n.Phase] {
		return true
	}
	if op := n.Operation; op != nil && op.Type == string(rollout.ActionUpgrade) {
		return true
	}
	return n.Phase == v1alpha1.NodeVerifying && n.RebootCount > 0
}

// reconciled records a reconcile that persisted a decision.
func (m *Metrics) reconciled(set *v1alpha1.MachineConfigSet, now time.Time) {
	key := types.NamespacedName{Namespace: set.Namespace, Name: set.Name}
	m.lastSuccess.DeletePartialMatch(partial(key))
	m.lastSuccess.With(setLabels(key, set.Spec.ClusterRef.Name)).Set(float64(now.UnixNano()) / 1e9)
}

// forget drops every per-set series of a deleted set.
func (m *Metrics) forget(key types.NamespacedName) {
	for _, v := range []*prometheus.GaugeVec{m.info, m.suspended, m.rolloutPhase, m.nodes, m.nodesOutOfSync,
		m.stalled, m.approvalRequired, m.sourceReady, m.lastSuccess, m.nodeDisrupted} {
		v.DeletePartialMatch(partial(key))
	}
}

// action records one executed action.
func (m *Metrics) action(cluster string, t rollout.ActionType, d time.Duration, err error) {
	result := resultSuccess
	switch {
	case errors.Is(err, talos.ErrRejected) || errors.Is(err, talos.ErrUpgradeFailed):
		result = resultRejected
	case err != nil:
		result = resultError
	}
	l := prometheus.Labels{labelCluster: cluster, labelAction: string(t), labelResult: result}
	m.actions.With(l).Inc()
	m.actionDuration.With(l).Observe(d.Seconds())
}

func boolValue(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// instrumentTalos counts the calls and errors of a Talos client.
func (m *Metrics) instrumentTalos(c talos.Client, cluster string) talos.Client {
	if c == nil {
		return nil
	}
	return &talosMetrics{Client: c, m: m, cluster: cluster}
}

type talosMetrics struct {
	talos.Client
	m       *Metrics
	cluster string
}

func (t *talosMetrics) record(method string, err error) {
	t.m.talosRequests.WithLabelValues(t.cluster, method).Inc()
	kind := ""
	switch {
	case err == nil, errors.Is(err, talos.ErrNotPersisted):
		// A missing persisted configuration is a normal answer, decision 21.
		return
	case errors.Is(err, talos.ErrUnreachable):
		kind = talosErrUnreachable
	case errors.Is(err, talos.ErrRejected), errors.Is(err, talos.ErrUpgradeFailed):
		kind = talosErrRejected
	default:
		kind = talosErrOther
	}
	t.m.talosErrors.WithLabelValues(t.cluster, method, kind).Inc()
}

func (t *talosMetrics) MachineConfig(ctx context.Context, node string) ([]byte, error) {
	b, err := t.Client.MachineConfig(ctx, node)
	t.record("MachineConfig", err)
	return b, err
}

func (t *talosMetrics) PersistedConfig(ctx context.Context, node string) ([]byte, error) {
	b, err := t.Client.PersistedConfig(ctx, node)
	t.record("PersistedConfig", err)
	return b, err
}

func (t *talosMetrics) Apply(ctx context.Context, node string, cfg []byte, mode talos.ApplyMode, dryRun bool) (talos.ApplyResult, error) {
	res, err := t.Client.Apply(ctx, node, cfg, mode, dryRun)
	t.record("Apply", err)
	return res, err
}

func (t *talosMetrics) ApplyTry(ctx context.Context, node string, cfg []byte, timeout time.Duration) (talos.ApplyResult, error) {
	res, err := t.Client.ApplyTry(ctx, node, cfg, timeout)
	t.record("ApplyTry", err)
	return res, err
}

func (t *talosMetrics) PullImage(ctx context.Context, node, image string) error {
	err := t.Client.PullImage(ctx, node, image)
	t.record("PullImage", err)
	return err
}

func (t *talosMetrics) Upgrade(ctx context.Context, node, image string) error {
	err := t.Client.Upgrade(ctx, node, image)
	t.record("Upgrade", err)
	return err
}

func (t *talosMetrics) Reboot(ctx context.Context, node string) error {
	err := t.Client.Reboot(ctx, node)
	t.record("Reboot", err)
	return err
}

func (t *talosMetrics) EtcdForfeitLeadership(ctx context.Context, node string) error {
	err := t.Client.EtcdForfeitLeadership(ctx, node)
	t.record("EtcdForfeitLeadership", err)
	return err
}

func (t *talosMetrics) Version(ctx context.Context, node string) (string, error) {
	v, err := t.Client.Version(ctx, node)
	t.record("Version", err)
	return v, err
}

func (t *talosMetrics) BootID(ctx context.Context, node string) (string, error) {
	v, err := t.Client.BootID(ctx, node)
	t.record("BootID", err)
	return v, err
}

func (t *talosMetrics) Health(ctx context.Context, node string) (talos.NodeHealth, error) {
	h, err := t.Client.Health(ctx, node)
	t.record("Health", err)
	return h, err
}

func (t *talosMetrics) EtcdMembers(ctx context.Context, node string) ([]talos.EtcdMember, error) {
	ms, err := t.Client.EtcdMembers(ctx, node)
	t.record("EtcdMembers", err)
	return ms, err
}

func (t *talosMetrics) EtcdHealthy(ctx context.Context, node string) (bool, error) {
	ok, err := t.Client.EtcdHealthy(ctx, node)
	t.record("EtcdHealthy", err)
	return ok, err
}

func (t *talosMetrics) MetaValue(ctx context.Context, node string, key uint8) (string, bool, error) {
	v, found, err := t.Client.MetaValue(ctx, node, key)
	t.record("MetaValue", err)
	return v, found, err
}

func (t *talosMetrics) WriteMeta(ctx context.Context, node string, key uint8, value []byte) error {
	err := t.Client.WriteMeta(ctx, node, key, value)
	t.record("WriteMeta", err)
	return err
}

func (t *talosMetrics) MaintenanceMode(ctx context.Context, node string) (bool, error) {
	ok, err := t.Client.MaintenanceMode(ctx, node)
	t.record("MaintenanceMode", err)
	return ok, err
}
