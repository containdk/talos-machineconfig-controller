package kubernetes

import (
	"context"
	"fmt"
	"regexp"
	"slices"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// problemConditions are node conditions that must not be True on a healthy node.
var problemConditions = []corev1.NodeConditionType{
	corev1.NodeMemoryPressure,
	corev1.NodeDiskPressure,
	corev1.NodePIDPressure,
	corev1.NodeNetworkUnavailable,
}

// problemTaints are the taints the node lifecycle controller and kubelet set
// for an unhealthy node. node.kubernetes.io/unschedulable is left out: it is
// the cordon, reported as Unschedulable.
var problemTaints = []string{
	corev1.TaintNodeNotReady,
	corev1.TaintNodeUnreachable,
	"node.kubernetes.io/out-of-disk",
	corev1.TaintNodeMemoryPressure,
	corev1.TaintNodeDiskPressure,
	corev1.TaintNodePIDPressure,
	corev1.TaintNodeNetworkUnavailable,
}

type cluster struct {
	c client.Client
}

func newCluster(c client.Client) *cluster {
	return &cluster{c: c}
}

var _ Cluster = (*cluster)(nil)

func (k *cluster) Node(ctx context.Context, name string) (NodeState, error) {
	var node corev1.Node
	if err := k.c.Get(ctx, client.ObjectKey{Name: name}, &node); err != nil {
		if apierrors.IsNotFound(err) {
			return NodeState{}, nil
		}
		return NodeState{}, fmt.Errorf("getting node %s: %w", name, err)
	}
	return nodeState(&node), nil
}

func nodeState(node *corev1.Node) NodeState {
	s := NodeState{
		Exists:         true,
		Unschedulable:  node.Spec.Unschedulable,
		KubeletVersion: kubeletVersion(node.Status.NodeInfo.KubeletVersion),
	}
	for _, c := range node.Status.Conditions {
		if c.Type == corev1.NodeReady {
			s.Ready = c.Status == corev1.ConditionTrue
			continue
		}
		if c.Status == corev1.ConditionTrue && slices.Contains(problemConditions, c.Type) {
			s.Problems = append(s.Problems, string(c.Type))
		}
	}
	for _, t := range node.Spec.Taints {
		if slices.Contains(problemTaints, t.Key) {
			s.Problems = append(s.Problems, fmt.Sprintf("taint %s:%s", t.Key, t.Effect))
		}
	}
	return s
}

func (k *cluster) UnavailableNodes(ctx context.Context) ([]string, error) {
	var nodes corev1.NodeList
	if err := k.c.List(ctx, &nodes); err != nil {
		return nil, fmt.Errorf("listing nodes: %w", err)
	}
	var out []string
	for i := range nodes.Items {
		s := nodeState(&nodes.Items[i])
		if !s.Ready || s.Unschedulable {
			out = append(out, nodes.Items[i].Name)
		}
	}
	slices.Sort(out)
	return out, nil
}

func (k *cluster) Cordon(ctx context.Context, name string) (bool, error) {
	return k.setUnschedulable(ctx, name, true)
}

func (k *cluster) Uncordon(ctx context.Context, name string) error {
	_, err := k.setUnschedulable(ctx, name, false)
	return err
}

// setUnschedulable patches spec.unschedulable and reports the previous value.
func (k *cluster) setUnschedulable(ctx context.Context, name string, value bool) (bool, error) {
	var node corev1.Node
	if err := k.c.Get(ctx, client.ObjectKey{Name: name}, &node); err != nil {
		return false, fmt.Errorf("getting node %s: %w", name, err)
	}
	was := node.Spec.Unschedulable
	if was == value {
		return was, nil
	}
	patch := client.MergeFrom(node.DeepCopy())
	node.Spec.Unschedulable = value
	if err := k.c.Patch(ctx, &node, patch); err != nil {
		return was, fmt.Errorf("setting node %s unschedulable=%t: %w", name, value, err)
	}
	return was, nil
}

const (
	// Talos runs kube-apiserver as a static pod that the kubelet mirrors into
	// kube-system with the label k8s-app=kube-apiserver.
	apiServerLabelKey   = "k8s-app"
	apiServerLabelValue = "kube-apiserver"
)

func (k *cluster) APIServer(ctx context.Context, name string) (APIServerState, error) {
	var pods corev1.PodList
	err := k.c.List(ctx, &pods,
		client.InNamespace(metav1.NamespaceSystem),
		client.MatchingLabels{apiServerLabelKey: apiServerLabelValue},
		client.MatchingFields{podNodeNameField: name},
	)
	if err != nil {
		return APIServerState{}, fmt.Errorf("listing kube-apiserver pods on node %s: %w", name, err)
	}
	var s APIServerState
	for i := range pods.Items {
		p := &pods.Items[i]
		v := apiServerVersion(p)
		if podRunningAndReady(p) {
			return APIServerState{Ready: true, Version: v}, nil
		}
		if s.Version == "" {
			s.Version = v
		}
	}
	return s, nil
}

// apiServerVersion returns the vX.Y.Z of the kube-apiserver container's image
// tag. The mirror pod carries the static pod's spec, so after talosctl
// upgrade-k8s it names the new image.
func apiServerVersion(p *corev1.Pod) string {
	for _, c := range p.Spec.Containers {
		if c.Name == apiServerLabelValue {
			return imageVersion(c.Image)
		}
	}
	return ""
}

var (
	imageTagVersion = regexp.MustCompile(`:v(\d+\.\d+\.\d+)`)
	leadingVersion  = regexp.MustCompile(`^v?(\d+\.\d+\.\d+)`)
)

// imageVersion returns the leading vX.Y.Z of an image tag, or "". It reads
// tags the way pkg/machineconfig does, so the two compare.
func imageVersion(image string) string {
	m := imageTagVersion.FindStringSubmatch(image)
	if m == nil {
		return ""
	}
	return "v" + m[1]
}

// kubeletVersion returns the leading vX.Y.Z of a reported kubelet version, or
// "". A pre-release or build suffix is dropped, as imageVersion drops it.
func kubeletVersion(v string) string {
	m := leadingVersion.FindStringSubmatch(v)
	if m == nil {
		return ""
	}
	return "v" + m[1]
}

func podRunningAndReady(pod *corev1.Pod) bool {
	if pod.Status.Phase != corev1.PodRunning {
		return false
	}
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}
