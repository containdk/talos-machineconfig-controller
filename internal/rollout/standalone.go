package rollout

import (
	"fmt"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
)

// controlPlane reports whether the node runs an etcd member and an API
// server. A node without Kubernetes runs neither, whatever its machine type.
func (d *decider) controlPlane(n *v1alpha1.NodeStatus, obs Observation) bool {
	return !d.in.Cluster.NoKubernetes && isControlPlane(n, obs)
}

// kubeReady reports whether Kubernetes holds the node back.
func (d *decider) kubeReady(obs Observation) bool {
	return d.in.Cluster.NoKubernetes || obs.KubeReady
}

// kubernetesFound returns what contradicts a cluster declared to run no
// Kubernetes, or "". Without this check a wrong declaration would reboot
// nodes of a Kubernetes cluster undrained and without regard to etcd quorum.
func (d *decider) kubernetesFound() string {
	if !d.in.Cluster.NoKubernetes {
		return ""
	}
	for i := range d.st.Nodes {
		n := &d.st.Nodes[i]
		if len(d.desiredNode(n.Name).Kubernetes) > 0 {
			return fmt.Sprintf("the TalosCluster has kubernetes None, but the configuration of node %s names Kubernetes images", n.Name)
		}
		if obs, ok := d.reachable(n); ok && !obs.KubernetesAbsent {
			return fmt.Sprintf("the TalosCluster has kubernetes None, but node %s runs the kubelet or etcd, or its services could not be read", n.Name)
		}
	}
	return ""
}
