package kubernetes

import (
	"context"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// podNodeNameField is served as a field selector by the API server.
	podNodeNameField = "spec.nodeName"

	virtLauncherLabel = "kubevirt.io"
	virtLauncherValue = "virt-launcher"
)

func (k *cluster) DrainStep(ctx context.Context, name string) (DrainResult, error) {
	var pods corev1.PodList
	if err := k.c.List(ctx, &pods, client.MatchingFields{podNodeNameField: name}); err != nil {
		return DrainResult{}, fmt.Errorf("listing pods on node %s: %w", name, err)
	}
	var res DrainResult
	for i := range pods.Items {
		pod := &pods.Items[i]
		if !mustLeave(pod) {
			continue
		}
		id := pod.Namespace + "/" + pod.Name
		// A terminating pod still has to leave, so the drain waits for it,
		// but it is not evicted again.
		if pod.DeletionTimestamp != nil {
			res.Remaining++
			continue
		}
		// kubectl drain evicts a pod without a controller only with --force,
		// and the controller never forces.
		if metav1.GetControllerOf(pod) == nil {
			res.Remaining++
			res.BlockedBy = append(res.BlockedBy, id+": unmanaged pod")
			continue
		}
		err := k.evict(ctx, pod)
		switch {
		case err == nil:
			res.Remaining++
		case apierrors.IsNotFound(err):
		case apierrors.IsTooManyRequests(err) && isVirtLauncher(pod):
			// KubeVirt's webhook refuses the eviction of a LiveMigrate VMI with
			// 429 while it migrates the VMI away; the pod leaves when that ends.
			res.Remaining++
			res.Migrating = append(res.Migrating, id+": migrating")
		case apierrors.IsTooManyRequests(err):
			res.Remaining++
			res.BlockedBy = append(res.BlockedBy, id+": disruption budget")
		default:
			return DrainResult{}, fmt.Errorf("evicting pod %s: %w", id, err)
		}
	}
	slices.Sort(res.BlockedBy)
	slices.Sort(res.Migrating)
	res.Done = res.Remaining == 0
	return res, nil
}

// mustLeave reports whether the pod has to be gone before the node is drained.
func mustLeave(pod *corev1.Pod) bool {
	if _, mirror := pod.Annotations[corev1.MirrorPodAnnotationKey]; mirror {
		return false
	}
	if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
		return false
	}
	if ref := metav1.GetControllerOf(pod); ref != nil && ref.Kind == "DaemonSet" {
		return false
	}
	return true
}

func isVirtLauncher(pod *corev1.Pod) bool {
	return pod.Labels[virtLauncherLabel] == virtLauncherValue
}

// evict leaves the grace period unset so the pod's own terminationGracePeriodSeconds
// applies. The UID precondition keeps a StatefulSet's replacement pod of the same
// name from being evicted by a stale list.
func (k *cluster) evict(ctx context.Context, pod *corev1.Pod) error {
	eviction := &policyv1.Eviction{
		ObjectMeta:    metav1.ObjectMeta{Name: pod.Name, Namespace: pod.Namespace},
		DeleteOptions: &metav1.DeleteOptions{},
	}
	if pod.UID != "" {
		uid := pod.UID
		eviction.DeleteOptions.Preconditions = &metav1.Preconditions{UID: &uid}
	}
	return k.c.SubResource("eviction").Create(ctx, pod, eviction)
}
