// Package oneshot runs the controller's reconciler against Talos nodes without
// Kubernetes, once, from local files. The reconciler is the same one the
// controller runs; this package gives it a file instead of an API server.
package oneshot

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	fluxmeta "github.com/fluxcd/pkg/apis/meta"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/clock"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
	"github.com/containdk/talos-machineconfig-controller/internal/controller"
	"github.com/containdk/talos-machineconfig-controller/internal/rollout"
	"github.com/containdk/talos-machineconfig-controller/internal/runner"
	"github.com/containdk/talos-machineconfig-controller/internal/source"
	"github.com/containdk/talos-machineconfig-controller/internal/talos"
	"github.com/containdk/talos-machineconfig-controller/pkg/machineconfig"
)

// ErrAwaitingApproval means the rollout needs an approval to go on. State is
// kept, and a later Apply with the approval continues it.
var ErrAwaitingApproval = errors.New("awaiting approval")

const (
	namespace       = "local"
	talosconfigName = "talosconfig"
	secretsName     = "talos-secrets"
	sourceName      = "directory"

	// maxWait bounds the wait between two passes. The reconciler asks for
	// longer ones where a watch would wake it, and here nothing does.
	maxWait = 10 * time.Second
)

// Options say what to apply to which nodes.
type Options struct {
	// Cluster names the cluster in the state file and in messages.
	Cluster string
	// ConfigDir holds one directory per node, as docs/contract.md describes.
	ConfigDir string
	// Talosconfig is the path of the client configuration, and Context the
	// context to use from it, empty for its current one.
	Talosconfig string
	Context     string
	// TalosSecrets and BootstrapSecrets are the paths of the files tokens
	// are resolved from. BootstrapSecrets may be empty.
	TalosSecrets     string
	BootstrapSecrets string
	// StateFile keeps the rollout between runs.
	StateFile string

	// Approval approves reboots and Talos upgrades of one rollout, as
	// <digest> or <digest>/<id>.
	Approval string
	// Resume continues a paused rollout.
	Resume bool
	// HealthTimeout, RebootTimeout and Stabilization default as the fields of
	// a MachineConfigSet do. Stabilization is the period after a live change.
	HealthTimeout time.Duration
	RebootTimeout time.Duration
	Stabilization time.Duration

	Talos talos.Factory
	Log   logr.Logger
	// Out receives what an operator reads.
	Out io.Writer

	// clock and wait are replaced in tests.
	clock clock.WithTicker
	wait  func(ctx context.Context, d time.Duration, wake <-chan struct{}) error
}

type run struct {
	o     Options
	store *store
	r     *controller.MachineConfigSetReconciler
	wake  chan struct{}
}

// newRun loads the files and the state. With save false nothing is written.
func newRun(ctx context.Context, o Options, mode v1alpha1.ConfigMode, save bool) (*run, error) {
	if errs := validation.IsDNS1123Label(o.Cluster); len(errs) > 0 {
		return nil, fmt.Errorf("cluster name %q: %s", o.Cluster, strings.Join(errs, ", "))
	}
	if o.clock == nil {
		o.clock = clock.RealClock{}
	}
	if o.wait == nil {
		o.wait = sleep
	}
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, sourcev1.AddToScheme, v1alpha1.AddToScheme} {
		if err := add(scheme); err != nil {
			return nil, err
		}
	}
	dir, err := readDirectory(o.ConfigDir)
	if err != nil {
		return nil, err
	}
	st, err := openStore(scheme, o.Cluster, o.StateFile, save)
	if err != nil {
		return nil, err
	}
	run := &run{o: o, store: st, wake: make(chan struct{}, 1)}
	if err := run.load(ctx, dir.revision, mode); err != nil {
		return nil, err
	}
	run.r = &controller.MachineConfigSetReconciler{
		Client:              st,
		Recorder:            recorder{o.Log},
		Fetcher:             dir,
		Snapshots:           source.NewSnapshotStore(st, scheme),
		Talos:               o.Talos,
		ControllerNamespace: namespace,
		Metrics:             controller.NewMetrics(prometheus.NewRegistry()),
		Now:                 o.clock.Now,
		Clock:               o.clock,
		Runner: runner.New(runner.WithClock(o.clock), runner.WithOnDone(func(runner.Key) {
			select {
			case run.wake <- struct{}{}:
			default:
			}
		})),
	}
	return run, nil
}

// load puts the objects a cluster would hold into the store. Only the set's
// status survives from an earlier run; its spec always comes from the options.
func (r *run) load(ctx context.Context, revision string, mode v1alpha1.ConfigMode) error {
	talosconfig, err := os.ReadFile(r.o.Talosconfig)
	if err != nil {
		return fmt.Errorf("reading the talosconfig: %w", err)
	}
	secrets := map[string][]byte{}
	for key, path := range map[string]string{
		machineconfig.SecretKeyTalosSecrets:     r.o.TalosSecrets,
		machineconfig.SecretKeyBootstrapSecrets: r.o.BootstrapSecrets,
	} {
		if path == "" {
			continue
		}
		if secrets[key], err = os.ReadFile(path); err != nil {
			return fmt.Errorf("reading %s: %w", key, err)
		}
	}
	om := func(name string) metav1.ObjectMeta { return metav1.ObjectMeta{Namespace: namespace, Name: name} }
	for _, obj := range []client.Object{
		&corev1.Secret{ObjectMeta: om(talosconfigName), Data: map[string][]byte{"talosconfig": talosconfig}},
		&corev1.Secret{ObjectMeta: om(secretsName), Data: secrets},
		&sourcev1.GitRepository{ObjectMeta: om(sourceName), Status: sourcev1.GitRepositoryStatus{Artifact: &fluxmeta.Artifact{Revision: revision}}},
		&v1alpha1.TalosCluster{ObjectMeta: om(r.o.Cluster), Spec: v1alpha1.TalosClusterSpec{
			Kubernetes:           v1alpha1.KubernetesNone,
			TalosconfigSecretRef: v1alpha1.SecretKeyReference{Name: talosconfigName},
			SecretsSecretRef:     v1alpha1.LocalObjectReference{Name: secretsName},
			Context:              r.o.Context,
		}},
	} {
		if err := r.store.Create(ctx, obj); err != nil {
			return err
		}
	}

	set, err := r.set(ctx)
	missing := apierrors.IsNotFound(err)
	if err != nil && !missing {
		return err
	}
	if missing {
		set = &v1alpha1.MachineConfigSet{ObjectMeta: om(r.o.Cluster)}
	}
	set.Spec = v1alpha1.MachineConfigSetSpec{
		ClusterRef: v1alpha1.LocalObjectReference{Name: r.o.Cluster},
		SourceRef:  v1alpha1.SourceReference{Kind: sourcev1.GitRepositoryKind, Name: sourceName},
		Path:       ".",
		Mode:       mode,
		Rollout: v1alpha1.RolloutPolicy{
			RebootPolicy: v1alpha1.RebootPolicyManual,
			// Nothing else upgrades these nodes, and the approval still gates it.
			TalosUpgrade:  v1alpha1.TalosUpgradeController,
			RebootTimeout: metav1.Duration{Duration: r.o.RebootTimeout},
			Cooldown:      metav1.Duration{Duration: time.Minute},
			HealthChecks: v1alpha1.HealthCheckPolicy{
				Timeout:             metav1.Duration{Duration: r.o.HealthTimeout},
				StabilizationPeriod: metav1.Duration{Duration: r.o.Stabilization},
			},
		},
	}
	if r.o.Approval != "" {
		digest, id, _ := strings.Cut(r.o.Approval, "/")
		set.Spec.Rollout.ApprovedReboot = &v1alpha1.RebootApproval{Digest: digest, ID: id}
	}
	set.Annotations = nil
	if r.o.Resume {
		set.Annotations = map[string]string{v1alpha1.AnnotationResume: r.o.clock.Now().UTC().Format(time.RFC3339Nano)}
	}
	if mode == v1alpha1.ModeDiffOnly {
		// A plan compares the nodes with the directory, not with the
		// snapshot an unfinished rollout is pinned to.
		set.Status.Rollout = nil
	}
	if missing {
		return r.store.Create(ctx, set)
	}
	return r.store.Update(ctx, set)
}

func (r *run) set(ctx context.Context) (*v1alpha1.MachineConfigSet, error) {
	var set v1alpha1.MachineConfigSet
	err := r.store.Get(ctx, client.ObjectKey{Namespace: namespace, Name: r.o.Cluster}, &set)
	return &set, err
}

// pass runs one reconcile and returns the set it left.
func (r *run) pass(ctx context.Context) (*v1alpha1.MachineConfigSet, time.Duration, error) {
	res, err := r.r.Reconcile(ctrl.LoggerInto(ctx, r.o.Log), ctrl.Request{NamespacedName: client.ObjectKey{Namespace: namespace, Name: r.o.Cluster}})
	if err != nil {
		return nil, 0, err
	}
	set, err := r.set(ctx)
	return set, res.RequeueAfter, err
}

// Plan reports what Apply would change. It sends nothing to a node that
// changes it, and writes no state.
func Plan(ctx context.Context, o Options) error {
	r, err := newRun(ctx, o, v1alpha1.ModeDiffOnly, false)
	if err != nil {
		return err
	}
	defer r.r.Runner.Stop()
	set, _, err := r.pass(ctx)
	if err != nil {
		return err
	}
	if msg := stalled(set); msg != "" {
		return errors.New(msg)
	}
	r.printPlan(set)
	return missingNodes(set)
}

func (r *run) printPlan(set *v1alpha1.MachineConfigSet) {
	nodes := make([]rollout.DesiredNode, 0, len(set.Status.Nodes))
	differ, reboot := 0, false
	for _, n := range set.Status.Nodes {
		nodes = append(nodes, rollout.DesiredNode{Name: n.Name, Digest: n.DesiredDigest})
		if n.Phase == v1alpha1.NodeOutOfSync {
			differ++
			reboot = reboot || n.RebootRequired
		}
	}
	r.printf("cluster %s, digest %s\n", r.o.Cluster, controller.RolloutDigest(nodes))
	for _, n := range set.Status.Nodes {
		if n.Phase != v1alpha1.NodeOutOfSync {
			r.printf("  %s: %s %s\n", n.Name, n.Phase, n.Message)
			continue
		}
		how := "live"
		if n.RebootRequired {
			how = "needs a reboot"
		}
		r.printf("  %s: %d change(s), %s\n", n.Name, n.ChangeCount, how)
		for _, c := range n.Changes {
			r.printf("    %-18s %s\n", c.Class, c.Path)
		}
		if more := int(n.ChangeCount) - len(n.Changes); more > 0 {
			r.printf("    and %d more\n", more)
		}
	}
	switch {
	case differ == 0:
		r.printf("nothing to apply\n")
	case reboot:
		r.printf("apply reboots nodes; approve it with --approve and the digest above\n")
	default:
		r.printf("apply changes %d node(s) without a reboot\n", differ)
	}
}

// Apply runs passes until every node runs the desired configuration, or the
// rollout cannot go on without an operator. One pass is not enough: a live
// change is tried, watched and then committed, each in a pass of its own.
func Apply(ctx context.Context, o Options) error {
	unlock, err := lockState(o.StateFile)
	if err != nil {
		return err
	}
	defer unlock()
	r, err := newRun(ctx, o, v1alpha1.ModeReconcile, true)
	if err != nil {
		return err
	}
	defer r.r.Runner.Stop()
	last := ""
	for {
		set, wait, err := r.pass(ctx)
		if err != nil {
			return err
		}
		if msg := progress(set); msg != last {
			r.printf("%s\n", msg)
			last = msg
		}
		if done, err := outcome(set); done {
			return err
		}
		if wait <= 0 || wait > maxWait {
			wait = maxWait
		}
		if err := r.o.wait(ctx, wait, r.wake); err != nil {
			return fmt.Errorf("stopped before the rollout finished, run apply again to continue it: %w", err)
		}
	}
}

// outcome reports whether nothing more happens without an operator, and the
// error to end with.
func outcome(set *v1alpha1.MachineConfigSet) (bool, error) {
	if slices.ContainsFunc(set.Status.Nodes, func(n v1alpha1.NodeStatus) bool { return n.Operation != nil }) {
		// Leaving now would cancel an installer pull or install.
		return false, nil
	}
	if msg := stalled(set); msg != "" {
		return true, errors.New(msg)
	}
	if ro := set.Status.Rollout; ro != nil && ro.Phase != v1alpha1.RolloutCompleted {
		switch ro.Phase {
		case v1alpha1.RolloutAwaitingApproval:
			c := meta.FindStatusCondition(set.Status.Conditions, v1alpha1.ConditionApprovalRequired)
			if c == nil || c.Status != metav1.ConditionTrue {
				return false, nil
			}
			return true, fmt.Errorf("%w: %s; pass it with --approve, digest %s", ErrAwaitingApproval, c.Message, ro.Digest)
		case v1alpha1.RolloutPaused, v1alpha1.RolloutFailed:
			return true, fmt.Errorf("the rollout is paused: %s; pass --resume once it is dealt with", ro.Message)
		}
		return false, nil
	}
	c := meta.FindStatusCondition(set.Status.Conditions, v1alpha1.ConditionReady)
	if c != nil && c.Reason == rollout.ReasonRolloutReplaced {
		return false, nil
	}
	if c == nil || c.Status != metav1.ConditionTrue {
		msg := "the set reports no Ready condition"
		if c != nil {
			msg = c.Message
		}
		return true, errors.New(msg)
	}
	return true, missingNodes(set)
}

// missingNodes is an error when a node was left out. The controller waits for
// such a node; a single run must not report it as done.
func missingNodes(set *v1alpha1.MachineConfigSet) error {
	var out []string
	for _, n := range set.Status.Nodes {
		switch n.Phase {
		case v1alpha1.NodeInSync, v1alpha1.NodeCompleted, v1alpha1.NodeOutOfSync:
		default:
			out = append(out, fmt.Sprintf("%s: %s", n.Name, n.Message))
		}
	}
	if len(out) == 0 {
		return nil
	}
	return fmt.Errorf("not every node could be checked: %s", strings.Join(out, "; "))
}

func stalled(set *v1alpha1.MachineConfigSet) string {
	c := meta.FindStatusCondition(set.Status.Conditions, v1alpha1.ConditionStalled)
	if c == nil || c.Status != metav1.ConditionTrue {
		return ""
	}
	if ro := set.Status.Rollout; ro != nil && ro.Phase == v1alpha1.RolloutAwaitingApproval {
		return ""
	}
	return fmt.Sprintf("%s: %s", c.Reason, c.Message)
}

func progress(set *v1alpha1.MachineConfigSet) string {
	if ro := set.Status.Rollout; ro != nil && ro.Phase != v1alpha1.RolloutCompleted {
		for _, n := range set.Status.Nodes {
			if n.Name == ro.CurrentNode {
				return fmt.Sprintf("%s: %s: %s", ro.Phase, n.Phase, ro.Message)
			}
		}
		return fmt.Sprintf("%s: %s", ro.Phase, ro.Message)
	}
	if c := meta.FindStatusCondition(set.Status.Conditions, v1alpha1.ConditionReady); c != nil {
		return c.Message
	}
	return ""
}

func (r *run) printf(format string, args ...any) { _, _ = fmt.Fprintf(r.o.Out, format, args...) }

func sleep(ctx context.Context, d time.Duration, wake <-chan struct{}) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
	case <-wake:
	}
	return nil
}

// recorder logs the events a cluster would record.
type recorder struct{ log logr.Logger }

func (r recorder) Eventf(_, _ runtime.Object, eventtype, reason, _, note string, args ...any) {
	r.log.Info(fmt.Sprintf(note, args...), "event", eventtype, "reason", reason)
}
