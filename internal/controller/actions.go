package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
	"github.com/containdk/talos-machineconfig-controller/internal/rollout"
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
	switch act.Type {
	case rollout.ActionPin:
		return a.pin(ctx)
	case rollout.ActionUnpin:
		return a.unpin(ctx)
	case rollout.ActionAcquireLease:
		return a.r.leases.acquire(ctx, a.cluster.Name, holderIdentity(a.set))
	case rollout.ActionReleaseLease:
		return a.r.leases.release(ctx, a.cluster.Name, holderIdentity(a.set))
	case rollout.ActionDryRun:
		return a.apply(ctx, act.Node, talos.ApplyNoReboot, true)
	case rollout.ActionApplyTry:
		return a.try(ctx, act.Node, act.TryTimeout)
	case rollout.ActionCommit:
		return a.commit(ctx, act)
	case rollout.ActionApplyStaged:
		return a.apply(ctx, act.Node, talos.ApplyStaged, false)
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

// target is the node's resolved configuration and the address to send it to.
func (a *actionRun) target(node string) ([]byte, string, error) {
	cfg, ok := a.ds.Resolved[node]
	if !ok {
		return nil, "", fmt.Errorf("node %s is not in the desired state", node)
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
