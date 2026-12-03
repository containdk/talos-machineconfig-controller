package controller

import (
	"context"
	"fmt"
	"math"
	"sync"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// DefaultLeaseDuration is how long a disruption lease stays valid without renewal.
// Every reconcile of the holder renews it, and so does every installer pull or
// install it runs, so it only runs out when the holder stops reconciling.
const DefaultLeaseDuration = 15 * time.Minute

// leaseName is the disruption lease of one Talos cluster.
func leaseName(cluster string) string { return "talos-disruption-" + cluster }

// leaseManager implements the per-cluster disruption lease. Reads go to the API
// server directly, because a stale cache could hand the lease to two sets.
// The reconciles and the heartbeats of running operations share it, and mu
// keeps their read-then-update renewals from conflicting with each other.
type leaseManager struct {
	mu        sync.Mutex
	client    client.Client
	reader    client.Reader
	namespace string
	duration  time.Duration
	now       func() time.Time
}

func (l *leaseManager) get(ctx context.Context, cluster string) (*coordinationv1.Lease, error) {
	var lease coordinationv1.Lease
	err := l.reader.Get(ctx, types.NamespacedName{Namespace: l.namespace, Name: leaseName(cluster)}, &lease)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading lease: %w", err)
	}
	return &lease, nil
}

func (l *leaseManager) expired(lease *coordinationv1.Lease) bool {
	if lease.Spec.HolderIdentity == nil || *lease.Spec.HolderIdentity == "" {
		return true
	}
	if lease.Spec.RenewTime == nil || lease.Spec.LeaseDurationSeconds == nil {
		return true
	}
	end := lease.Spec.RenewTime.Add(time.Duration(*lease.Spec.LeaseDurationSeconds) * time.Second)
	return !l.now().Before(end)
}

// holds reports whether holder holds the lease, and renews it if so.
func (l *leaseManager) holds(ctx context.Context, cluster, holder string) (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	lease, err := l.get(ctx, cluster)
	if err != nil || lease == nil {
		return false, err
	}
	if l.expired(lease) || *lease.Spec.HolderIdentity != holder {
		return false, nil
	}
	l.stamp(lease, holder, false)
	if err := l.client.Update(ctx, lease); err != nil {
		return false, fmt.Errorf("renewing lease: %w", err)
	}
	return true, nil
}

// acquire takes the lease if it is free, expired, or already held by holder.
func (l *leaseManager) acquire(ctx context.Context, cluster, holder string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	lease, err := l.get(ctx, cluster)
	if err != nil {
		return err
	}
	if lease == nil {
		lease = &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: l.namespace, Name: leaseName(cluster)}}
		l.stamp(lease, holder, true)
		if err := l.client.Create(ctx, lease); err != nil {
			return fmt.Errorf("creating lease: %w", err)
		}
		return nil
	}
	current := ptr.Deref(lease.Spec.HolderIdentity, "")
	if current != holder && !l.expired(lease) {
		return fmt.Errorf("disruption lease of cluster %s is held by %s", cluster, current)
	}
	l.stamp(lease, holder, current != holder)
	// Update carries the resourceVersion, so two sets racing for an expired lease cannot both win.
	if err := l.client.Update(ctx, lease); err != nil {
		return fmt.Errorf("taking lease: %w", err)
	}
	return nil
}

// release deletes the lease if holder holds it.
func (l *leaseManager) release(ctx context.Context, cluster, holder string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	lease, err := l.get(ctx, cluster)
	if err != nil || lease == nil {
		return err
	}
	if ptr.Deref(lease.Spec.HolderIdentity, "") != holder {
		return nil
	}
	err = l.client.Delete(ctx, lease, client.Preconditions{ResourceVersion: &lease.ResourceVersion})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("releasing lease: %w", err)
	}
	return nil
}

func (l *leaseManager) stamp(lease *coordinationv1.Lease, holder string, newHolder bool) {
	now := metav1.NewMicroTime(l.now())
	lease.Spec.HolderIdentity = ptr.To(holder)
	secs := min(l.duration/time.Second, math.MaxInt32)
	lease.Spec.LeaseDurationSeconds = ptr.To(int32(secs)) //nolint:gosec // clamped to MaxInt32 above
	lease.Spec.RenewTime = &now
	if newHolder {
		lease.Spec.AcquireTime = &now
		lease.Spec.LeaseTransitions = ptr.To(ptr.Deref(lease.Spec.LeaseTransitions, 0) + 1)
	}
}
