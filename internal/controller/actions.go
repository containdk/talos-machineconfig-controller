package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
	"github.com/containdk/talos-machineconfig-controller/internal/imageref"
	"github.com/containdk/talos-machineconfig-controller/internal/rollout"
	"github.com/containdk/talos-machineconfig-controller/internal/runner"
	"github.com/containdk/talos-machineconfig-controller/internal/source"
	"github.com/containdk/talos-machineconfig-controller/internal/talos"
)

var errNoKubernetes = errors.New("kubernetes API of the target cluster unavailable")

// actionRun executes the actions of one decision against the state observed in the same reconcile.
type actionRun struct {
	r            *MachineConfigSetReconciler
	set          *v1alpha1.MachineConfigSet
	setKey       types.NamespacedName
	cluster      *v1alpha1.TalosCluster
	ds           *desiredState
	obs          *observation
	prevSnapshot string
}

func (a *actionRun) execute(ctx context.Context, act rollout.Action) error {
	if act.Node != "" && a.needsApprovalRecord(act.Type) {
		if err := a.ensureApprovalRecord(ctx, act.Node); err != nil {
			return err
		}
	}
	switch act.Type {
	case rollout.ActionPin:
		return a.pin(ctx)
	case rollout.ActionUnpin:
		return a.unpin(ctx)
	case rollout.ActionAcquireLease:
		return a.r.leases.acquire(ctx, a.cluster.Name, holderIdentity(a.set))
	case rollout.ActionReleaseLease:
		return a.r.leases.release(ctx, a.cluster.Name, holderIdentity(a.set))
	case rollout.ActionHandOver:
		return a.r.stepDown(ctx)
	case rollout.ActionDryRun:
		return a.apply(ctx, act.Node, talos.ApplyNoReboot, true)
	case rollout.ActionApplyTry:
		return a.try(ctx, act.Node, act.TryTimeout)
	case rollout.ActionCommit:
		return a.commit(ctx, act)
	case rollout.ActionApplyStaged:
		return a.apply(ctx, act.Node, talos.ApplyStaged, false)
	case rollout.ActionPullInstaller:
		return a.pullInstaller(ctx, act.Node)
	case rollout.ActionUpgrade:
		return a.upgrade(ctx, act.Node)
	case rollout.ActionReboot:
		addr, err := a.address(act.Node)
		if err != nil {
			return err
		}
		if act.ForfeitEtcd {
			if err := a.forfeitEtcd(ctx, act.Node, addr); err != nil {
				return err
			}
		}
		return a.obs.Talos.Reboot(ctx, addr)
	case rollout.ActionCordon:
		return a.cordon(ctx, act.Node)
	case rollout.ActionUncordon:
		if a.obs.Kube == nil {
			return errNoKubernetes
		}
		return a.obs.Kube.Uncordon(ctx, act.Node)
	case rollout.ActionDrainStep:
		if a.obs.Kube == nil {
			return errNoKubernetes
		}
		res, err := a.obs.Kube.DrainStep(ctx, act.Node)
		if err != nil {
			return err
		}
		a.r.mu.Lock()
		a.r.drains[nodeKey{a.setKey, act.Node}] = res
		a.r.mu.Unlock()
		return nil
	default:
		return fmt.Errorf("unknown action %q", act.Type)
	}
}

// pin saves the snapshot and records its name. The store owns the naming, so
// the name is only known after Save and needs a second status patch.
func (a *actionRun) pin(ctx context.Context) error {
	name, err := a.r.Snapshots.Save(ctx, a.set, a.ds.Desired.Digest, source.Snapshot{Revision: a.ds.Revision, Nodes: a.ds.Nodes})
	if err != nil {
		return err
	}
	if a.set.Status.Rollout == nil || a.set.Status.Rollout.SnapshotName == name {
		return nil
	}
	base := a.set.DeepCopy()
	a.set.Status.Rollout.SnapshotName = name
	return a.r.patchStatus(ctx, base, a.set)
}

func (a *actionRun) unpin(ctx context.Context) error {
	name := a.prevSnapshot
	if name == "" && a.set.Status.Rollout != nil {
		name = a.set.Status.Rollout.SnapshotName
	}
	if name == "" {
		return nil
	}
	return a.r.Snapshots.Delete(ctx, a.set.Namespace, name)
}

// apply sends the node's resolved configuration, or only validates it on the
// node when dryRun is set. The dry run, the try and the commit all send the
// same bytes from the same desired state, so what was verified is what gets
// persisted. A rejection reaches status through LastAction.Error like any
// other failed action.
func (a *actionRun) apply(ctx context.Context, node string, mode talos.ApplyMode, dryRun bool) error {
	cfg, addr, err := a.target(node)
	if err != nil {
		return err
	}
	res, err := a.obs.Talos.Apply(ctx, addr, cfg, mode, dryRun)
	if err != nil {
		return err
	}
	log := ctrl.LoggerFrom(ctx).WithValues("node", node, "mode", res.Mode, "warnings", res.Warnings)
	if dryRun {
		// In a dry run Talos appends a configuration diff to ModeDetails. The
		// client keeps the first line; this guards a client that does not.
		log.Info("dry run accepted", "details", firstLine(res.ModeDetails))
		return nil
	}
	log.Info("applied machine configuration")
	return nil
}

// Talos pulls and installs within the call, so these run far longer than
// DefaultCallTimeout. The installer image is a few hundred megabytes. Both
// run in the operation runner, never in the reconcile.
const (
	pullTimeout    = 10 * time.Minute
	upgradeTimeout = 15 * time.Minute
	// defaultBusyRetry is how long an install waits before it asks again
	// when Talos reports one already running, as after a restart mid-install.
	defaultBusyRetry = 10 * time.Second
)

// errStarted reports that an action was handed to the operation runner. It
// is not a failure: the result is recorded in a later reconcile.
var errStarted = errors.New("started in the operation runner")

// installer returns the reference to pull and install the node's installer
// by, repository@digest, and the address to reach the node at.
func (a *actionRun) installer(node string) (string, string, error) {
	cfg, addr, err := a.target(node)
	if err != nil {
		return "", "", err
	}
	image, err := a.r.InstallerImage(cfg)
	if err != nil {
		return "", "", err
	}
	if image == "" {
		return "", "", fmt.Errorf("the configuration of node %s names no versioned installer image", node)
	}
	ref, err := installerRef(image)
	if err != nil {
		return "", "", fmt.Errorf("node %s: %w", node, err)
	}
	return ref, addr, nil
}

// installerRef returns the reference Talos pulls and installs an installer
// image by. Decide already refuses an installer without a digest; this keeps
// a tag, which a registry can move, from reaching a node all the same.
func installerRef(image string) (string, error) {
	ref := imageref.Parse(image).Pinned()
	if ref == "" {
		return "", fmt.Errorf("the installer %s names no digest", image)
	}
	return ref, nil
}

// pullInstaller starts the pull of the node's installer ahead of the
// rollout's first drain. The outcome goes to the node's upgrade status, not
// LastAction, since it runs for nodes other than the one in progress.
func (a *actionRun) pullInstaller(ctx context.Context, node string) error {
	image, addr, err := a.installer(node)
	if err == nil {
		err = a.start(ctx, rollout.ActionPullInstaller, node, func(ctx context.Context, tcl talos.Client, _ func(string)) error {
			ctx, cancel := context.WithTimeout(ctx, pullTimeout)
			defer cancel()
			return tcl.PullImage(ctx, addr, image)
		})
	}
	if err != nil {
		a.r.recordPull(ctx, a.set, node, err)
		return err
	}
	return errStarted
}

// upgrade starts the install of the new Talos version into the inactive boot
// slot. It pulls first: LifecycleService.Upgrade does not pull, and the image
// pulled before the drain may have been garbage-collected since.
func (a *actionRun) upgrade(ctx context.Context, node string) error {
	image, addr, err := a.installer(node)
	if err != nil {
		return err
	}
	busyRetry := a.r.busyRetry
	err = a.start(ctx, rollout.ActionUpgrade, node, func(ctx context.Context, tcl talos.Client, report func(string)) error {
		pctx, cancel := context.WithTimeout(talos.WithProgress(ctx, func(line string) { report("pulling the installer: " + line) }), pullTimeout)
		err := tcl.PullImage(pctx, addr, image)
		cancel()
		if err != nil {
			return fmt.Errorf("pulling the installer: %w", err)
		}
		uctx, cancel := context.WithTimeout(ctx, upgradeTimeout)
		defer cancel()
		for {
			err := tcl.Upgrade(uctx, addr, image)
			if !installRunning(err) {
				return err
			}
			// An install this controller started before a restart or a
			// leadership change may still run on the node. Starting
			// another would be refused, and counting the refusal as an
			// attempt could fail a node whose install is fine.
			report("waiting for an install already running on the node")
			select {
			case <-uctx.Done():
				return err
			case <-time.After(busyRetry):
			}
		}
	})
	if err != nil {
		return err
	}
	return errStarted
}

// installRunning reports whether Talos refused an install because another
// one runs on the node.
func installRunning(err error) bool {
	if err == nil {
		return false
	}
	st, ok := status.FromError(err)
	return ok && st.Code() == codes.FailedPrecondition && strings.Contains(st.Message(), "already in progress")
}

// start hands a long Talos call to the operation runner under the intent
// Decide persisted for it. The call runs with the logger of this reconcile
// and the Talos client it observed with, renews the set's disruption lease
// while it runs, and reports the progress Talos streams.
func (a *actionRun) start(ctx context.Context, action rollout.ActionType, node string, call func(context.Context, talos.Client, func(string)) error) error {
	intent, ok := operationIntent(a.set, action, node)
	if !ok {
		return fmt.Errorf("no %s intent recorded for node %s", action, node)
	}
	log := ctrl.LoggerFrom(ctx).WithValues("node", node, "action", action)
	tcl, leases, metrics := a.obs.Talos, a.r.leases, a.r.Metrics
	cluster, holder := a.cluster.Name, holderIdentity(a.set)
	key := runner.Key{Set: a.setKey, Node: node, Action: string(action), Intent: intent}
	return a.r.Runner.Run(key, runner.Op{
		Run: func(ctx context.Context, progress func(string)) error {
			ctx = ctrl.LoggerInto(ctx, log)
			began := time.Now()
			err := call(talos.WithProgress(ctx, progress), tcl, progress)
			metrics.action(cluster, action, time.Since(began), err)
			return err
		},
		// A reconcile renews the lease too, but one that keeps failing,
		// such as on an unreachable Kubernetes API, must not let the lease
		// run out under a drained node while its install runs.
		Heartbeat: func(ctx context.Context) {
			held, err := leases.holds(ctx, cluster, holder)
			if err != nil {
				log.Error(err, "renewing the disruption lease during the operation")
				return
			}
			log.V(1).Info("disruption lease heartbeat", "held", held)
		},
		HeartbeatEvery: a.r.LeaseDuration / 3,
	})
}

// etcdForfeitTimeout bounds the leadership handover before a reboot.
const etcdForfeitTimeout = time.Minute

// commit persists the tried configuration. Talos persists a NO_REBOOT apply
// whatever the node runs, so a commit that arrives after the node reverted
// its try, or rebooted, would persist the reverted bytes without any check.
// The boot ID and the active configuration are read again right before the
// call, and nothing is sent past the deadline or on a mismatch.
func (a *actionRun) commit(ctx context.Context, act rollout.Action) error {
	now := a.r.Now()
	if !act.Deadline.IsZero() && !now.Before(act.Deadline) {
		return fmt.Errorf("commit deadline %s passed", act.Deadline.UTC().Format(time.RFC3339))
	}
	cfg, addr, err := a.target(act.Node)
	if err != nil {
		return err
	}
	bootID, err := a.obs.Talos.BootID(ctx, addr)
	if err != nil {
		return fmt.Errorf("reading the boot ID before the commit: %w", err)
	}
	if act.ExpectBootID != "" && bootID != act.ExpectBootID {
		return errors.New("node rebooted since the try was issued")
	}
	active, err := a.obs.Talos.MachineConfig(ctx, addr)
	if err != nil {
		return fmt.Errorf("reading the active configuration before the commit: %w", err)
	}
	res, err := a.r.Compare(cfg, active)
	if err != nil {
		return fmt.Errorf("comparing the active configuration before the commit: %w", err)
	}
	if !res.InSync() {
		return errors.New("node is not running the tried configuration")
	}
	if !act.Deadline.IsZero() {
		// Relative to the reconciler's clock, so an injected clock and the
		// context agree on when the window closes.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, act.Deadline.Sub(now))
		defer cancel()
	}
	return a.apply(ctx, act.Node, talos.ApplyNoReboot, false)
}

// forfeitEtcd hands etcd leadership to another member before the node
// reboots. A handover that fails stops the reboot: a leader going down
// mid-term costs the cluster an election while it is already a member short.
func (a *actionRun) forfeitEtcd(ctx context.Context, node, addr string) error {
	ctx, cancel := context.WithTimeout(ctx, etcdForfeitTimeout)
	defer cancel()
	if err := a.obs.Talos.EtcdForfeitLeadership(ctx, addr); err != nil {
		return fmt.Errorf("forfeiting etcd leadership: %w", err)
	}
	a.r.event(a.set, false, reasonEtcdForfeited, "forfeited etcd leadership on "+node)
	return nil
}

// try activates the configuration without persisting it. The node reverts it
// on its own after timeout unless a commit follows.
func (a *actionRun) try(ctx context.Context, node string, timeout time.Duration) error {
	cfg, addr, err := a.target(node)
	if err != nil {
		return err
	}
	res, err := a.obs.Talos.ApplyTry(ctx, addr, cfg, timeout)
	if err != nil {
		return err
	}
	ctrl.LoggerFrom(ctx).Info("tried machine configuration", "node", node, "mode", res.Mode, "tryTimeout", timeout, "warnings", res.Warnings)
	return nil
}

// target is the configuration to send the node and the address to send it
// to: the resolved one, or in a Kubernetes upgrade step the step's
// intermediate configuration built in this reconcile.
func (a *actionRun) target(node string) ([]byte, string, error) {
	cfg, ok := a.ds.Resolved[node]
	if !ok {
		return nil, "", fmt.Errorf("node %s is not in the desired state", node)
	}
	step := v1alpha1.KubernetesStep("")
	if ro := a.set.Status.Rollout; ro != nil && ro.Phase != v1alpha1.RolloutCompleted {
		step = ro.KubernetesStep
	}
	if step != a.obs.Step {
		// Decide moved to another step after the nodes were observed
		// against this one. Sending either configuration would apply
		// something no decision checked.
		return nil, "", fmt.Errorf("the rollout moved from Kubernetes step %q to %q since node %s was observed", a.obs.Step, step, node)
	}
	if len(rollout.StepComponents(step)) > 0 {
		if cfg, ok = a.obs.Targets[node]; !ok {
			return nil, "", fmt.Errorf("no intermediate configuration of the %s step was built for node %s", step, node)
		}
	}
	addr, err := a.address(node)
	if err != nil {
		return nil, "", err
	}
	return cfg, addr, nil
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return strings.TrimSpace(line)
}

// cordon cordons a node. Decide set CordonedByController optimistically; a node
// that was already cordoned is corrected, so it is never uncordoned by us.
func (a *actionRun) cordon(ctx context.Context, node string) error {
	if a.obs.Kube == nil {
		return errNoKubernetes
	}
	already, err := a.obs.Kube.Cordon(ctx, node)
	if err != nil || !already {
		return err
	}
	base := a.set.DeepCopy()
	changed := false
	for i := range a.set.Status.Nodes {
		if n := &a.set.Status.Nodes[i]; n.Name == node && n.CordonedByController {
			n.CordonedByController = false
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return a.r.patchStatus(ctx, base, a.set)
}

// address is the Talos API address that answered in this reconcile, else the desired one.
func (a *actionRun) address(node string) (string, error) {
	if addr, ok := a.obs.Addresses[node]; ok {
		return addr, nil
	}
	for _, n := range a.ds.Desired.Nodes {
		if n.Name == node {
			return n.Address, nil
		}
	}
	return "", fmt.Errorf("node %s is not in the desired state", node)
}
