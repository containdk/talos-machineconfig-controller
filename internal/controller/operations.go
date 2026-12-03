package controller

import (
	"context"
	"errors"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
	"github.com/containdk/talos-machineconfig-controller/internal/rollout"
	"github.com/containdk/talos-machineconfig-controller/internal/runner"
	"github.com/containdk/talos-machineconfig-controller/internal/talos"
)

// operationActions are the actions that run in the operation runner.
var operationActions = []rollout.ActionType{rollout.ActionPullInstaller, rollout.ActionUpgrade}

// queueOperationDone queues a reconcile of the operation's set. A full queue
// drops the event: Decide requeues a set with an operation in flight anyway.
func (r *MachineConfigSetReconciler) queueOperationDone(k runner.Key) {
	obj := &v1alpha1.MachineConfigSet{ObjectMeta: metav1.ObjectMeta{Namespace: k.Set.Namespace, Name: k.Set.Name}}
	select {
	case r.operationDone <- event.GenericEvent{Object: obj}:
	default:
	}
}

// operationIntent identifies the persisted intent of an operation: when it
// was issued and which attempt it is. A result is recorded only against the
// intent it ran for, so the result of an attempt Decide has since replaced
// is dropped. Seconds, because status keeps no finer time.
func operationIntent(set *v1alpha1.MachineConfigSet, action rollout.ActionType, node string) (string, bool) {
	n := nodeStatusOf(set, node)
	if n == nil {
		return "", false
	}
	switch action {
	case rollout.ActionUpgrade:
		if la := n.LastAction; la != nil && la.Type == string(action) {
			return fmt.Sprintf("%d/%d", la.IssuedAt.Unix(), la.Attempt), true
		}
	case rollout.ActionPullInstaller:
		if u := n.Upgrade; u != nil && u.PullIssuedAt != nil {
			return fmt.Sprintf("%d/%d", u.PullIssuedAt.Unix(), u.PullAttempts), true
		}
	}
	return "", false
}

// recordOperations writes the results of the set's finished operations into
// its status, before Decide reads it, and forgets them once written. A result
// whose intent is not the one in status is kept but not written: the status
// may come from a cache that has not seen the intent yet, and if Decide has
// replaced the intent instead, the next operation in the slot replaces it.
func (r *MachineConfigSetReconciler) recordOperations(ctx context.Context, set *v1alpha1.MachineConfigSet) error {
	log := ctrl.LoggerFrom(ctx)
	setKey := client.ObjectKeyFromObject(set)
	base := set.DeepCopy()
	changed := false
	var done []runner.Key
	for _, st := range r.Runner.List(setKey) {
		if !st.Done {
			continue
		}
		action := rollout.ActionType(st.Key.Action)
		if !intentMatches(set, st.Key) {
			log.V(1).Info("keeping the result of an operation whose intent status does not show", "action", action, "node", st.Key.Node)
			continue
		}
		done = append(done, st.Key)
		n := nodeStatusOf(set, st.Key.Node)
		msg := ""
		if st.Err != nil {
			msg = fmt.Sprintf("%s on %s failed: %v", action, st.Key.Node, st.Err)
			log.Error(st.Err, "action failed", "action", action, "node", st.Key.Node)
			r.event(set, true, reasonActionFailed, msg)
		}
		switch action {
		case rollout.ActionPullInstaller:
			n.Upgrade.Pulled = st.Err == nil
			n.Upgrade.PullError = ""
			if st.Err != nil {
				n.Upgrade.PullError = truncate(st.Err.Error(), 256)
			} else {
				log.Info("pulled the Talos installer", "node", st.Key.Node)
			}
		case rollout.ActionUpgrade:
			la := *n.LastAction
			la.Acknowledged = st.Err == nil
			la.Error = truncate(msg, 256)
			la.Rejected = errors.Is(st.Err, talos.ErrUpgradeFailed)
			n.LastAction = &la
			if st.Err != nil {
				r.mu.Lock()
				r.actionErrors[nodeKey{setKey, st.Key.Node}] = msg
				r.mu.Unlock()
			} else {
				log.Info("installed the Talos upgrade into the inactive boot slot", "node", st.Key.Node)
			}
		}
		changed = true
	}
	if changed {
		if err := r.patchStatus(ctx, base, set); err != nil {
			return fmt.Errorf("recording operation results: %w", err)
		}
	}
	for _, k := range done {
		r.Runner.Forget(k)
	}
	return nil
}

func intentMatches(set *v1alpha1.MachineConfigSet, k runner.Key) bool {
	intent, ok := operationIntent(set, rollout.ActionType(k.Action), k.Node)
	return ok && intent == k.Intent
}

// inFlight lists the operations of the set per node: those running, and
// those finished under the intent status shows with the result not recorded
// yet. A finished one under another intent is not listed, so Decide may issue
// the operation again.
func (r *MachineConfigSetReconciler) inFlight(set *v1alpha1.MachineConfigSet) map[string][]rollout.ActionType {
	var out map[string][]rollout.ActionType
	for _, st := range r.Runner.List(client.ObjectKeyFromObject(set)) {
		if st.Done && !intentMatches(set, st.Key) {
			continue
		}
		if out == nil {
			out = map[string][]rollout.ActionType{}
		}
		out[st.Key.Node] = append(out[st.Key.Node], rollout.ActionType(st.Key.Action))
	}
	return out
}

// annotateOperations shows each running operation, with the progress Talos
// streamed, on its node's status.
func (r *MachineConfigSetReconciler) annotateOperations(setKey types.NamespacedName, set *v1alpha1.MachineConfigSet) {
	for i := range set.Status.Nodes {
		n := &set.Status.Nodes[i]
		n.Operation = nil
		for _, action := range operationActions {
			st, ok := r.Runner.Lookup(setKey, n.Name, string(action))
			if !ok || st.Done {
				continue
			}
			n.Operation = &v1alpha1.OperationStatus{
				Type:      string(action),
				StartedAt: metav1.NewTime(st.StartedAt),
				Progress:  truncate(st.Progress, 256),
			}
		}
	}
}

func nodeStatusOf(set *v1alpha1.MachineConfigSet, name string) *v1alpha1.NodeStatus {
	for i := range set.Status.Nodes {
		if set.Status.Nodes[i].Name == name {
			return &set.Status.Nodes[i]
		}
	}
	return nil
}
