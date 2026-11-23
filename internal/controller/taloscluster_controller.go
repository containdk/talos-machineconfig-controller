package controller

import (
	"context"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
	"github.com/containdk/talos-machineconfig-controller/internal/kubernetes"
	"github.com/containdk/talos-machineconfig-controller/internal/talos"
)

// TalosCluster condition reasons.
const (
	ReasonValid              = "Valid"
	ReasonTalosconfigInvalid = "TalosconfigInvalid"
	ReasonKubeconfigInvalid  = "KubeconfigInvalid"
)

// TalosClusterReconciler checks that a TalosCluster's Secrets exist and parse.
// It calls no node; reachability shows in the MachineConfigSet.
type TalosClusterReconciler struct {
	Client     client.Client
	Talos      talos.Factory
	Kubernetes kubernetes.Factory
}

// Reconcile sets the Ready condition of one TalosCluster.
func (r *TalosClusterReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var tc v1alpha1.TalosCluster
	if err := r.Client.Get(ctx, req.NamespacedName, &tc); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	base := tc.DeepCopy()

	status, reason, msg, err := r.validate(ctx, &tc)
	if err != nil {
		return ctrl.Result{}, err
	}
	tc.Status.ObservedGeneration = tc.Generation
	meta.SetStatusCondition(&tc.Status.Conditions, metav1.Condition{
		Type:               v1alpha1.ConditionReady,
		Status:             status,
		Reason:             reason,
		Message:            msg,
		ObservedGeneration: tc.Generation,
	})
	return ctrl.Result{}, r.Client.Status().Patch(ctx, &tc, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
}

func (r *TalosClusterReconciler) validate(ctx context.Context, tc *v1alpha1.TalosCluster) (metav1.ConditionStatus, string, string, error) {
	creds, err := loadCredentials(ctx, r.Client, tc, true)
	if ce, ok := errors.AsType[*credentialError](err); ok {
		return metav1.ConditionFalse, ce.Reason, ce.Message, nil
	}
	if err != nil {
		return "", "", "", err
	}
	tcl, err := r.Talos.New(ctx, creds.Talosconfig, tc.Spec.Context)
	if err != nil {
		return metav1.ConditionFalse, ReasonTalosconfigInvalid, fmt.Sprintf("talosconfig: %v", err), nil
	}
	_ = tcl.Close()
	if creds.Kubeconfig != nil {
		if _, err := r.Kubernetes.New(ctx, creds.Kubeconfig); err != nil {
			return metav1.ConditionFalse, ReasonKubeconfigInvalid, fmt.Sprintf("kubeconfig: %v", err), nil
		}
	}
	return metav1.ConditionTrue, ReasonValid, "Secrets are present and parse", nil
}

// SetupWithManager registers the reconciler. SetupIndexes must have run.
func (r *TalosClusterReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("taloscluster").
		For(&v1alpha1.TalosCluster{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, o client.Object) []reconcile.Request {
			var out []reconcile.Request
			for _, k := range clustersForSecret(ctx, r.Client, o) {
				out = append(out, reconcile.Request{NamespacedName: k})
			}
			return out
		})).
		Complete(r)
}
