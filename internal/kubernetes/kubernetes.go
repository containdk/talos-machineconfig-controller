// Package kubernetes gives the controller access to a target cluster's
// Kubernetes API: node readiness, cordon, eviction-based drain and CEL checks.
package kubernetes

import (
	"context"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
)

// NodeState is the Kubernetes view of a node.
type NodeState struct {
	Exists        bool
	Ready         bool
	Unschedulable bool
	// Problems lists unacceptable conditions or taints, such as MemoryPressure.
	Problems []string
	// KubeletVersion is the vX.Y.Z the node's kubelet reports, empty when
	// it reports none.
	KubeletVersion string
}

// APIServerState is the kube-apiserver static pod on a control plane.
type APIServerState struct {
	// Ready is true when a kube-apiserver pod on the node is running and ready.
	Ready bool
	// Version is the vX.Y.Z of the pod's image tag, empty when unknown.
	Version string
}

// DrainResult is the outcome of one drain step. Draining is incremental: each
// call evicts what it can and reports what remains, and the caller requeues.
type DrainResult struct {
	// Remaining counts pods that still have to leave the node.
	Remaining int
	// BlockedBy names pods whose eviction was refused, such as by a PodDisruptionBudget.
	BlockedBy []string
	// Migrating names KubeVirt virt-launcher pods whose eviction started a live
	// migration. They count in Remaining but are not blocked.
	Migrating []string
	// AttachedVolumes names volumes still attached to the node once its pods have
	// left, other than those of pods that stay. A reboot waits for them to detach.
	AttachedVolumes []string
	// Done is true when no pod that must leave remains and no such volume is attached.
	Done bool
}

// CheckResult is the outcome of one health check.
type CheckResult struct {
	Check   string // kind/namespace/name or kind/selector
	Passed  bool
	Message string
}

// Cluster is one target cluster's Kubernetes API.
type Cluster interface {
	Node(ctx context.Context, name string) (NodeState, error)
	// UnavailableNodes lists every node of the cluster that is not Ready or is
	// unschedulable, including nodes outside any MachineConfigSet.
	UnavailableNodes(ctx context.Context) ([]string, error)
	// APIServer reports whether a kube-apiserver pod on the node is running
	// and ready, and the version it runs. Node Ready only means the kubelet
	// runs. Talos labels its static pod k8s-app=kube-apiserver in kube-system.
	APIServer(ctx context.Context, name string) (APIServerState, error)
	// Cordon marks the node unschedulable and reports whether it already was.
	Cordon(ctx context.Context, name string) (alreadyCordoned bool, err error)
	Uncordon(ctx context.Context, name string) error
	// DrainStep evicts eligible pods through the Eviction API. It never deletes a pod
	// directly, skips DaemonSet and mirror pods, and respects PodDisruptionBudgets.
	DrainStep(ctx context.Context, name string) (DrainResult, error)
	// RunChecks evaluates CEL health checks against objects in the cluster.
	RunChecks(ctx context.Context, checks []v1alpha1.HealthCheck) ([]CheckResult, error)
}

// Factory builds a Cluster for a TalosCluster. A nil kubeconfig means the
// cluster the controller runs in.
type Factory interface {
	New(ctx context.Context, kubeconfig []byte) (Cluster, error)
}
