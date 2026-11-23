package kubernetes

import (
	"context"
	"errors"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// requestTimeout bounds each API request so a reconcile cannot hang on an
// unreachable cluster.
const requestTimeout = 30 * time.Second

// NewFactory returns a Factory that uses inCluster for a nil kubeconfig.
func NewFactory(inCluster *rest.Config) Factory {
	return &factory{inCluster: inCluster}
}

type factory struct {
	inCluster *rest.Config
}

func (f *factory) New(_ context.Context, kubeconfig []byte) (Cluster, error) {
	cfg, err := f.restConfig(kubeconfig)
	if err != nil {
		return nil, err
	}
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return nil, fmt.Errorf("building scheme: %w", err)
	}
	// Without a Mapper, client.New uses a dynamic RESTMapper that discovers a
	// group-version on first use, which the CEL checks need for arbitrary kinds.
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return nil, fmt.Errorf("creating client: %w", err)
	}
	return newCluster(c), nil
}

func (f *factory) restConfig(kubeconfig []byte) (*rest.Config, error) {
	var cfg *rest.Config
	if kubeconfig == nil {
		if f.inCluster == nil {
			return nil, errors.New("no in-cluster config")
		}
		cfg = rest.CopyConfig(f.inCluster)
	} else {
		c, err := clientcmd.RESTConfigFromKubeConfig(kubeconfig)
		if err != nil {
			return nil, fmt.Errorf("parsing kubeconfig: %w", err)
		}
		cfg = c
		// The kubeconfig comes from a Secret. An exec or auth-provider plugin
		// would run a command or load a plugin inside the controller.
		if cfg.ExecProvider != nil || cfg.AuthProvider != nil {
			return nil, errors.New("kubeconfig uses an exec or auth-provider plugin, which is not allowed")
		}
	}
	if cfg.Insecure {
		return nil, errors.New("kubeconfig disables TLS verification, which is not allowed")
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = requestTimeout
	}
	return cfg, nil
}
