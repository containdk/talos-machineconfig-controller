package controller

import (
	"context"

	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
)

// Field indexes.
const (
	indexClusterRef      = "spec.clusterRef.name"
	indexSourceRef       = "spec.sourceRef"
	indexReferencedNames = "spec.referencedNames"
)

// SetupIndexes registers the field indexes both reconcilers use. Call it once per manager.
func SetupIndexes(ctx context.Context, mgr ctrl.Manager) error {
	fi := mgr.GetFieldIndexer()
	if err := fi.IndexField(ctx, &v1alpha1.MachineConfigSet{}, indexClusterRef, func(o client.Object) []string {
		return []string{o.(*v1alpha1.MachineConfigSet).Spec.ClusterRef.Name}
	}); err != nil {
		return err
	}
	if err := fi.IndexField(ctx, &v1alpha1.MachineConfigSet{}, indexSourceRef, func(o client.Object) []string {
		return []string{sourceKey(o.(*v1alpha1.MachineConfigSet))}
	}); err != nil {
		return err
	}
	return fi.IndexField(ctx, &v1alpha1.TalosCluster{}, indexReferencedNames, func(o client.Object) []string {
		return secretNames(o.(*v1alpha1.TalosCluster))
	})
}

func sourceKey(set *v1alpha1.MachineConfigSet) string {
	ns := set.Spec.SourceRef.Namespace
	if ns == "" {
		ns = set.Namespace
	}
	return ns + "/" + set.Spec.SourceRef.Name
}

func secretNames(tc *v1alpha1.TalosCluster) []string {
	out := []string{tc.Spec.TalosconfigSecretRef.Name, tc.Spec.SecretsSecretRef.Name}
	if tc.Spec.KubeconfigSecretRef != nil {
		out = append(out, tc.Spec.KubeconfigSecretRef.Name)
	}
	return out
}

// SetupWithManager registers the reconciler and its operation runner.
// SetupIndexes must have run. The runner needs leader election like the
// reconciler, so the manager stops its operations when leadership is lost.
func (r *MachineConfigSetReconciler) SetupWithManager(mgr ctrl.Manager) error {
	r.init()
	if err := mgr.Add(r.Runner); err != nil {
		return err
	}
	return ctrl.NewControllerManagedBy(mgr).
		Named("machineconfigset").
		// Approval and resume annotations do not bump the generation.
		For(&v1alpha1.MachineConfigSet{}, builder.WithPredicates(predicate.Or(
			predicate.GenerationChangedPredicate{}, predicate.AnnotationChangedPredicate{}))).
		Watches(&v1alpha1.TalosCluster{}, handler.EnqueueRequestsFromMapFunc(r.setsForCluster),
			builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&sourcev1.GitRepository{}, handler.EnqueueRequestsFromMapFunc(r.setsForSource)).
		Watches(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(r.setsForSecret)).
		WatchesRawSource(source.Channel(r.operationDone, &handler.EnqueueRequestForObject{})).
		Complete(r)
}

func (r *MachineConfigSetReconciler) setsForCluster(ctx context.Context, o client.Object) []reconcile.Request {
	return r.setsMatching(ctx, o.GetNamespace(), indexClusterRef, o.GetName())
}

func (r *MachineConfigSetReconciler) setsForSource(ctx context.Context, o client.Object) []reconcile.Request {
	return r.setsMatching(ctx, "", indexSourceRef, o.GetNamespace()+"/"+o.GetName())
}

func (r *MachineConfigSetReconciler) setsForSecret(ctx context.Context, o client.Object) []reconcile.Request {
	var out []reconcile.Request
	for _, tc := range clustersForSecret(ctx, r.Client, o) {
		out = append(out, r.setsMatching(ctx, tc.Namespace, indexClusterRef, tc.Name)...)
	}
	return out
}

func (r *MachineConfigSetReconciler) setsMatching(ctx context.Context, namespace, index, value string) []reconcile.Request {
	var list v1alpha1.MachineConfigSetList
	opts := []client.ListOption{client.MatchingFields{index: value}}
	if namespace != "" {
		opts = append(opts, client.InNamespace(namespace))
	}
	if err := r.Client.List(ctx, &list, opts...); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "listing MachineConfigSets", "index", index)
		return nil
	}
	out := make([]reconcile.Request, 0, len(list.Items))
	for _, s := range list.Items {
		out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&s)})
	}
	return out
}

func clustersForSecret(ctx context.Context, c client.Reader, secret client.Object) []types.NamespacedName {
	var list v1alpha1.TalosClusterList
	if err := c.List(ctx, &list, client.InNamespace(secret.GetNamespace()), client.MatchingFields{indexReferencedNames: secret.GetName()}); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "listing TalosClusters")
		return nil
	}
	out := make([]types.NamespacedName, 0, len(list.Items))
	for _, tc := range list.Items {
		out = append(out, client.ObjectKeyFromObject(&tc))
	}
	return out
}
