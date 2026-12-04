package controller

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
	"github.com/containdk/talos-machineconfig-controller/internal/rollout"
)

const (
	// labelReplica marks the presence Leases of the controller's replicas.
	labelReplica = "talos.netic.dk/replica"
	// annotationReplicaNode names the node a replica runs on.
	annotationReplicaNode = "talos.netic.dk/node"
	// replicaPruneAfter is how many lease durations an expired presence Lease
	// stays before a leader deletes it.
	replicaPruneAfter = 10
)

// NewReplicaIdentity returns an identity unique to this process: the pod name
// and a random suffix, so a restarted container has a new one.
func NewReplicaIdentity(pod string) (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generating replica identity: %w", err)
	}
	return pod + "_" + hex.EncodeToString(b), nil
}

// ReplicaPod returns the pod part of a replica identity. Pod names cannot
// contain an underscore, so the last one separates the random suffix.
func ReplicaPod(identity string) string {
	if i := strings.LastIndex(identity, "_"); i >= 0 {
		return identity[:i]
	}
	return identity
}

// AwaitHandover returns once no handover recorded by an earlier process of
// pod is open, so the process may join the leader election.
//
// A leader steps down by exiting, and its container restarts in the same pod
// within a second, while the named successor may wait up to a retry period
// to take the released lease. The restarted process has a new identity that
// the record does not name, so had it won the election it would hold the
// rollout. A handover is open while nobody has accepted it and its deadline
// has not passed; it ends early once a named successor holds leaderLease.
// After the deadline the process campaigns as before, and whichever replica
// wins applies the handover rules unchanged.
func AwaitHandover(ctx context.Context, r client.Reader, pod string, leaderLease client.ObjectKey,
	poll time.Duration, opts ...client.ListOption) error {
	log := ctrl.LoggerFrom(ctx).WithValues("pod", pod)
	logged := false
	t := time.NewTicker(poll)
	defer t.Stop()
	for {
		h, err := openHandover(ctx, r, pod, leaderLease, time.Now(), opts...)
		switch {
		case err != nil:
			// Campaigning is what the process did before this wait existed:
			// at worst a replica wins that the record does not name, and
			// it holds the rollout.
			log.Error(err, "checking for a handover by an earlier process of this pod; joining the leader election")
			return nil
		case h == nil:
			return nil
		case !logged:
			log.Info("waiting for a successor to take over before joining the leader election",
				"node", h.Node, "leader", h.Leader, "successors", h.Successors, "deadline", h.Deadline.Time)
			logged = true
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
}

// openHandover returns an open handover recorded by an earlier process of
// pod whose successors do not yet hold leaderLease, or nil.
func openHandover(ctx context.Context, r client.Reader, pod string, leaderLease client.ObjectKey,
	now time.Time, opts ...client.ListOption) (*v1alpha1.Handover, error) {
	var sets v1alpha1.MachineConfigSetList
	if err := r.List(ctx, &sets, opts...); err != nil {
		return nil, fmt.Errorf("listing MachineConfigSets: %w", err)
	}
	var open []*v1alpha1.Handover
	for i := range sets.Items {
		ro := sets.Items[i].Status.Rollout
		if ro == nil {
			continue
		}
		h := ro.Handover
		if h == nil || h.AcceptedBy != "" || h.Digest != ro.Digest || ReplicaPod(h.Leader) != pod || !now.Before(h.Deadline.Time) {
			continue
		}
		open = append(open, h)
	}
	if len(open) == 0 {
		return nil, nil
	}
	var lease coordinationv1.Lease
	switch err := r.Get(ctx, leaderLease, &lease); {
	case apierrors.IsNotFound(err):
		return open[0], nil
	case err != nil:
		return nil, fmt.Errorf("reading the leader election lease: %w", err)
	}
	holder := ptr.Deref(lease.Spec.HolderIdentity, "")
	for _, h := range open {
		if holder == "" || !slices.Contains(h.Successors, holder) {
			return h, nil
		}
	}
	return nil, nil
}

// Replica is this controller process among the replicas of its Deployment.
// Every replica keeps a presence Lease of its own renewed, leading or not, so
// the leader can tell which other replicas run, and on which node, before it
// hands over the node it runs on.
type Replica struct {
	// Identity is unique to the process, see NewReplicaIdentity.
	Identity string
	// Pod names the presence Lease.
	Pod string
	// Node is the node the process runs on.
	Node string
	// Namespace holds the presence Leases.
	Namespace string
	Client    client.Client
	// Reader reads the presence Leases past the cache.
	Reader client.Reader
	// LeaseDuration is the leader-election lease duration; presence Leases use it too.
	LeaseDuration time.Duration
	// StepDown gives up leadership. The process stops reconciling and exits.
	StepDown func()
	// Now defaults to time.Now.
	Now func() time.Time

	mu      sync.Mutex
	leading time.Time
}

func (r *Replica) now() time.Time {
	if r.Now == nil {
		return time.Now()
	}
	return r.Now()
}

func (r *Replica) leaseName() string { return "talos-replica-" + r.Pod }

// MarkLeading records when this process took leadership, once. Only a leader
// reconciles, so the first reconcile marks it too, at worst later than the
// election, which only makes the handover deadline stricter.
func (r *Replica) MarkLeading(t time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.leading.IsZero() {
		r.leading = t
	}
}

// LeadingSince is when this process took leadership, marking it now if unknown.
func (r *Replica) LeadingSince() time.Time {
	r.MarkLeading(r.now())
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.leading
}

// NeedLeaderElection is false: every replica announces itself.
func (r *Replica) NeedLeaderElection() bool { return false }

// Start renews the presence Lease until ctx ends, then deletes it.
func (r *Replica) Start(ctx context.Context) error {
	log := ctrl.LoggerFrom(ctx).WithValues("replica", r.Identity)
	period := max(r.LeaseDuration/3, time.Second)
	t := time.NewTicker(period)
	defer t.Stop()
	for {
		if err := r.renew(ctx); err != nil && ctx.Err() == nil {
			log.Error(err, "renewing the replica's presence lease")
		}
		select {
		case <-ctx.Done():
			if err := r.withdraw(); err != nil {
				log.Error(err, "deleting the replica's presence lease")
			}
			return nil
		case <-t.C:
		}
	}
}

// withdraw deletes the presence Lease, so the leader stops counting on this
// replica at once rather than when the Lease expires.
func (r *Replica) withdraw() error {
	// A fresh context: the manager's is already done.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	lease := &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: r.Namespace, Name: r.leaseName()}}
	if err := r.Client.Delete(ctx, lease); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}

func (r *Replica) renew(ctx context.Context) error {
	var lease coordinationv1.Lease
	err := r.Reader.Get(ctx, types.NamespacedName{Namespace: r.Namespace, Name: r.leaseName()}, &lease)
	switch {
	case apierrors.IsNotFound(err):
		lease = coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: r.Namespace, Name: r.leaseName()}}
		r.stamp(&lease)
		return r.Client.Create(ctx, &lease)
	case err != nil:
		return err
	}
	r.stamp(&lease)
	return r.Client.Update(ctx, &lease)
}

func (r *Replica) stamp(lease *coordinationv1.Lease) {
	now := metav1.NewMicroTime(r.now())
	if lease.Labels == nil {
		lease.Labels = map[string]string{}
	}
	lease.Labels[labelReplica] = "true"
	if lease.Annotations == nil {
		lease.Annotations = map[string]string{}
	}
	lease.Annotations[annotationReplicaNode] = r.Node
	if ptr.Deref(lease.Spec.HolderIdentity, "") != r.Identity {
		lease.Spec.AcquireTime = &now
	}
	lease.Spec.HolderIdentity = ptr.To(r.Identity)
	secs := min(r.LeaseDuration/time.Second, math.MaxInt32)
	lease.Spec.LeaseDurationSeconds = ptr.To(int32(secs)) //nolint:gosec // clamped to MaxInt32 above
	lease.Spec.RenewTime = &now
}

// Standbys lists the identities of the other running replicas on a node
// other than node. It deletes presence Leases long expired.
func (r *Replica) Standbys(ctx context.Context, node string) ([]string, error) {
	var list coordinationv1.LeaseList
	if err := r.Reader.List(ctx, &list, client.InNamespace(r.Namespace), client.MatchingLabels{labelReplica: "true"}); err != nil {
		return nil, fmt.Errorf("listing replicas: %w", err)
	}
	now := r.now()
	var out []string
	for i := range list.Items {
		l := &list.Items[i]
		holder := ptr.Deref(l.Spec.HolderIdentity, "")
		if holder == "" || holder == r.Identity || l.Spec.RenewTime == nil || l.Spec.LeaseDurationSeconds == nil {
			continue
		}
		d := time.Duration(*l.Spec.LeaseDurationSeconds) * time.Second
		end := l.Spec.RenewTime.Add(d)
		if !now.Before(end) {
			if now.After(l.Spec.RenewTime.Add(replicaPruneAfter * d)) {
				_ = r.Client.Delete(ctx, l, client.Preconditions{ResourceVersion: &l.ResourceVersion})
			}
			continue
		}
		if on := l.Annotations[annotationReplicaNode]; on == "" || on == node {
			continue
		}
		out = append(out, holder)
	}
	return out, nil
}

// busySets names the other MachineConfigSets with a node in a disruptive phase.
func (r *MachineConfigSetReconciler) busySets(ctx context.Context, set *v1alpha1.MachineConfigSet) ([]string, error) {
	var list v1alpha1.MachineConfigSetList
	if err := r.Client.List(ctx, &list); err != nil {
		return nil, err
	}
	var out []string
	for i := range list.Items {
		o := &list.Items[i]
		if o.Namespace == set.Namespace && o.Name == set.Name {
			continue
		}
		if busy(o) || r.operationsRunning(client.ObjectKeyFromObject(o)) {
			out = append(out, o.Namespace+"/"+o.Name)
		}
	}
	return out, nil
}

// replicaInput describes this process to Decide. Without a Replica the
// controller runs alone: it has no identity and no standby, so the node it
// runs on pauses as before handovers existed. Adopting holds either way: a
// process that never decided the set cannot know what another one did.
func (r *MachineConfigSetReconciler) replicaInput(ctx context.Context, set *v1alpha1.MachineConfigSet, controllerNode string) rollout.Replica {
	r.mu.Lock()
	adopting := !r.adopted[client.ObjectKeyFromObject(set)]
	r.mu.Unlock()
	rep := r.Replica
	if rep == nil {
		return rollout.Replica{Adopting: adopting}
	}
	in := rollout.Replica{Identity: rep.Identity, LeadingSince: rep.LeadingSince(), LeaseDuration: rep.LeaseDuration, Adopting: adopting}
	if controllerNode == "" {
		return in
	}
	log := ctrl.LoggerFrom(ctx)
	// An error leaves the list empty, which pauses rather than hands over.
	standbys, err := rep.Standbys(ctx, controllerNode)
	if err != nil {
		log.Error(err, "listing standby replicas")
	}
	in.Standbys = standbys
	busy, err := r.busySets(ctx, set)
	if err != nil {
		log.Error(err, "listing MachineConfigSets for the handover")
		busy = []string{"unknown: the MachineConfigSets could not be listed"}
	}
	in.Busy = busy
	return in
}

// stepDown executes ActionHandOver.
func (r *MachineConfigSetReconciler) stepDown(ctx context.Context) error {
	if r.Replica == nil || r.Replica.StepDown == nil {
		return fmt.Errorf("this replica cannot give up leadership")
	}
	ctrl.LoggerFrom(ctx).Info("giving up leadership for a handover", "replica", r.Replica.Identity)
	r.Replica.StepDown()
	return nil
}

// busy reports whether the set has a node in a disruptive phase.
func busy(set *v1alpha1.MachineConfigSet) bool {
	for _, n := range set.Status.Nodes {
		if rollout.Disruptive(n.Phase) {
			return true
		}
	}
	return false
}

// operationsRunning reports whether this process runs a Talos call for the
// set. A handover ends the process, which cancels the call.
func (r *MachineConfigSetReconciler) operationsRunning(key types.NamespacedName) bool {
	if r.Runner == nil {
		return false
	}
	for _, st := range r.Runner.List(key) {
		if !st.Done {
			return true
		}
	}
	return false
}
