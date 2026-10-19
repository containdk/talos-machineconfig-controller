package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// tuppr (home-operations/tuppr) upgrades Talos and Kubernetes on a cluster.
// A rollout holds while one of its upgrades is in progress, since both would
// otherwise write configuration and reboot nodes at the same time.
const (
	tupprAPIVersion        = "tuppr.home-operations.com/v1alpha1"
	tupprSuspendAnnotation = "tuppr.home-operations.com/suspend"
	// readerRequestTimeout bounds each request of a reader built from a kubeconfig.
	readerRequestTimeout = 30 * time.Second
)

var tupprKinds = []string{"TalosUpgrade", "KubernetesUpgrade"}

// ReaderFactory builds a reader of arbitrary kinds in a target cluster. A nil
// kubeconfig means the cluster the controller runs in.
type ReaderFactory interface {
	New(ctx context.Context, kubeconfig []byte) (client.Reader, error)
}

// NewReaderFactory returns a ReaderFactory that answers a nil kubeconfig with
// inCluster and builds a client for any other.
func NewReaderFactory(inCluster client.Reader) ReaderFactory {
	return &readerFactory{inCluster: inCluster}
}

type readerFactory struct {
	inCluster client.Reader
}

func (f *readerFactory) New(_ context.Context, kubeconfig []byte) (client.Reader, error) {
	if kubeconfig == nil {
		if f.inCluster == nil {
			return nil, errors.New("no in-cluster reader")
		}
		return f.inCluster, nil
	}
	cfg, err := clientcmd.RESTConfigFromKubeConfig(kubeconfig)
	if err != nil {
		return nil, fmt.Errorf("parsing kubeconfig: %w", err)
	}
	// The same rules as internal/kubernetes: the kubeconfig comes from a
	// Secret, and a plugin would run a command inside the controller.
	if cfg.ExecProvider != nil || cfg.AuthProvider != nil {
		return nil, errors.New("kubeconfig uses an exec or auth-provider plugin, which is not allowed")
	}
	if cfg.Insecure {
		return nil, errors.New("kubeconfig disables TLS verification, which is not allowed")
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = readerRequestTimeout
	}
	// The default options discover a group-version on first use, which an
	// unstructured list of a kind that may not exist needs.
	c, err := client.New(cfg, client.Options{})
	if err != nil {
		return nil, fmt.Errorf("creating client: %w", err)
	}
	return c, nil
}

// upgradeHolds lists the tuppr upgrades of a target cluster and returns a hold
// for each one in progress. A cluster without tuppr has no such kinds, and a
// cluster with none of its upgrades has no objects; neither holds. A listing
// that fails for any other reason holds, since the upgrade may be running.
func upgradeHolds(ctx context.Context, rd client.Reader) []string {
	var holds []string
	for _, kind := range tupprKinds {
		var list unstructured.UnstructuredList
		list.SetAPIVersion(tupprAPIVersion)
		list.SetKind(kind + "List")
		err := rd.List(ctx, &list)
		switch {
		case meta.IsNoMatchError(err) || apierrors.IsNotFound(err):
			continue
		case err != nil:
			holds = append(holds, fmt.Sprintf("tuppr %s could not be listed: %v", kind, err))
			continue
		}
		for _, obj := range list.Items {
			if phase, ok := upgradeInProgress(obj); ok {
				holds = append(holds, fmt.Sprintf("tuppr %s %s is in phase %s", kind, obj.GetName(), phase))
			}
		}
	}
	return holds
}

// upgradeInProgress returns the phase of an upgrade that is running. Every
// phase other than none, Completed and Failed counts, unless the upgrade is
// suspended, which tuppr honours before it goes on.
func upgradeInProgress(obj unstructured.Unstructured) (string, bool) {
	if obj.GetAnnotations()[tupprSuspendAnnotation] == "true" {
		return "", false
	}
	phase, _, _ := unstructured.NestedString(obj.Object, "status", "phase")
	switch phase {
	case "", "Completed", "Failed":
		return "", false
	}
	return phase, true
}
