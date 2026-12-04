// Command controller runs the Talos machine configuration controller.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"
	_ "time/tzdata" // The upgrade window names an IANA time zone; embedding the database keeps it independent of the image.

	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
	"github.com/containdk/talos-machineconfig-controller/internal/controller"
	"github.com/containdk/talos-machineconfig-controller/internal/kubernetes"
	"github.com/containdk/talos-machineconfig-controller/internal/source"
	"github.com/containdk/talos-machineconfig-controller/internal/talos"
)

const leaderElectionID = "talos-machineconfig-controller.netic.dk"

// Leader election timings, controller-runtime's defaults written out: a
// handover's deadline is three lease durations, and the standby takes a
// released lease within one retry period.
const (
	leaseDuration = 15 * time.Second
	renewDeadline = 10 * time.Second
	retryPeriod   = 2 * time.Second
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	var (
		metricsAddr       string
		probeAddr         string
		leaderElect       bool
		allowedNamespaces string
		artifactHost      string
	)
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "Address the metrics endpoint binds to. 0 disables it.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "Address the health probes bind to.")
	flag.BoolVar(&leaderElect, "leader-elect", true, "Use leader election, so only one replica reconciles.")
	flag.StringVar(&allowedNamespaces, "allowed-source-namespaces", "",
		"Comma-separated namespaces a GitRepository may live in. Empty allows only the MachineConfigSet's own namespace.")
	flag.StringVar(&artifactHost, "artifact-host", "",
		"Replace the host of every artifact URL, for running outside the cluster with source-controller port-forwarded.")
	flag.Parse()
	// Logs carry names, digests and field paths, never configuration values.
	ctrl.SetLogger(logr.FromSlogHandler(slog.NewJSONHandler(os.Stderr, nil)))

	namespace := os.Getenv("POD_NAMESPACE")
	if namespace == "" {
		return fmt.Errorf("POD_NAMESPACE must be set")
	}
	nodeName := os.Getenv("NODE_NAME")
	podName := os.Getenv("POD_NAME")
	if podName == "" {
		host, err := os.Hostname()
		if err != nil {
			return fmt.Errorf("POD_NAME is not set and the host name is unknown: %w", err)
		}
		podName = host
	}
	identity, err := controller.NewReplicaIdentity(podName)
	if err != nil {
		return err
	}

	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, sourcev1.AddToScheme, v1alpha1.AddToScheme} {
		if err := add(scheme); err != nil {
			return err
		}
	}

	cfg := ctrl.GetConfigOrDie()
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme: scheme,
		// The cluster Secrets hold Talos PKI. Cache only the controller's own namespace.
		Cache: cache.Options{ByObject: map[client.Object]cache.ByObject{
			&corev1.Secret{}: {Namespaces: map[string]cache.Config{namespace: {}}},
			// Rollout snapshots live here, and RBAC grants ConfigMaps in no
			// other namespace, so a cluster-wide informer is refused.
			&corev1.ConfigMap{}: {Namespaces: map[string]cache.Config{namespace: {}}},
		}},
		Metrics:                 metricsserver.Options{BindAddress: metricsAddr},
		HealthProbeBindAddress:  probeAddr,
		LeaderElection:          leaderElect,
		LeaderElectionID:        leaderElectionID,
		LeaderElectionNamespace: namespace,
		LeaseDuration:           new(leaseDuration),
		RenewDeadline:           new(renewDeadline),
		RetryPeriod:             new(retryPeriod),
		// The process exits right after the manager stops, so stepping down early is safe.
		LeaderElectionReleaseOnCancel: true,
	})
	if err != nil {
		return fmt.Errorf("creating manager: %w", err)
	}

	var fetchOpts []source.Option
	if ns := splitList(allowedNamespaces); len(ns) > 0 {
		fetchOpts = append(fetchOpts, source.WithAllowedNamespaces(ns...))
	}
	if artifactHost != "" {
		fetchOpts = append(fetchOpts, source.WithHostOverride(artifactHost))
	}

	talosFactory := talos.NewFactory()
	kubeFactory := kubernetes.NewFactory(cfg)

	// Cancelling ctx stops the manager and releases leadership, which is how
	// a replica hands over the node it runs on. The process then exits and
	// is restarted as a standby with a new identity, which stays out of the
	// election until a successor takes over or the handover deadline passes.
	ctx, stop := context.WithCancel(ctrl.SetupSignalHandler())
	defer stop()
	replica := &controller.Replica{
		Identity:      identity,
		Pod:           podName,
		Node:          nodeName,
		Namespace:     namespace,
		Client:        mgr.GetClient(),
		Reader:        mgr.GetAPIReader(),
		LeaseDuration: leaseDuration,
		StepDown:      stop,
	}
	if err := mgr.Add(replica); err != nil {
		return fmt.Errorf("adding the replica's presence: %w", err)
	}
	go func() {
		select {
		case <-mgr.Elected():
			replica.MarkLeading(time.Now())
		case <-ctx.Done():
		}
	}()
	if err := controller.SetupIndexes(ctx, mgr); err != nil {
		return fmt.Errorf("registering indexes: %w", err)
	}
	if err := (&controller.MachineConfigSetReconciler{
		Client:              mgr.GetClient(),
		APIReader:           mgr.GetAPIReader(),
		Recorder:            mgr.GetEventRecorder("talos-machineconfig-controller"),
		Fetcher:             source.NewFetcher(mgr.GetClient(), fetchOpts...),
		Snapshots:           source.NewSnapshotStore(mgr.GetClient(), mgr.GetScheme()),
		Talos:               talosFactory,
		Kubernetes:          kubeFactory,
		ControllerNamespace: namespace,
		ControllerNodeName:  nodeName,
		Replica:             replica,
	}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("setting up MachineConfigSet controller: %w", err)
	}
	if err := (&controller.TalosClusterReconciler{
		Client:     mgr.GetClient(),
		Talos:      talosFactory,
		Kubernetes: kubeFactory,
	}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("setting up TalosCluster controller: %w", err)
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		return err
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		return err
	}
	if leaderElect {
		// The wait ends by the handover deadline, three lease durations,
		// before the liveness probe fails a third time.
		lease := client.ObjectKey{Namespace: namespace, Name: leaderElectionID}
		if err := controller.AwaitHandover(ctx, mgr.GetAPIReader(), podName, lease, retryPeriod); err != nil {
			return err
		}
	}
	return mgr.Start(ctx)
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
