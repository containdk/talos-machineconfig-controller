package kubernetes

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/neticdk/go-stdlib/assert"
	"github.com/neticdk/go-stdlib/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
)

func newTestCluster(t *testing.T, funcs *interceptor.Funcs, objs ...client.Object) (*cluster, client.Client) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	b := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objs...).
		WithIndex(&corev1.Pod{}, podNodeNameField, func(o client.Object) []string {
			return []string{o.(*corev1.Pod).Spec.NodeName}
		})
	if funcs != nil {
		b = b.WithInterceptorFuncs(*funcs)
	}
	c := b.Build()
	return newCluster(c), c
}

func node(name string, ready, unschedulable bool, mod ...func(*corev1.Node)) *corev1.Node {
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
	}
	n := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       corev1.NodeSpec{Unschedulable: unschedulable},
		Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{
			{Type: corev1.NodeReady, Status: status},
		}},
	}
	for _, m := range mod {
		m(n)
	}
	return n
}

func TestNode(t *testing.T) {
	tests := []struct {
		name string
		node *corev1.Node
		want NodeState
	}{
		{name: "missing", want: NodeState{}},
		{
			name: "ready",
			node: node("n1", true, false),
			want: NodeState{Exists: true, Ready: true},
		},
		{
			name: "not ready and cordoned",
			node: node("n1", false, true),
			want: NodeState{Exists: true, Unschedulable: true},
		},
		{
			name: "pressure conditions and taints",
			node: node("n1", true, true, func(n *corev1.Node) {
				n.Status.Conditions = append(n.Status.Conditions,
					corev1.NodeCondition{Type: corev1.NodeMemoryPressure, Status: corev1.ConditionTrue},
					corev1.NodeCondition{Type: corev1.NodeDiskPressure, Status: corev1.ConditionFalse},
					corev1.NodeCondition{Type: corev1.NodePIDPressure, Status: corev1.ConditionTrue},
				)
				n.Spec.Taints = []corev1.Taint{
					{Key: corev1.TaintNodeUnschedulable, Effect: corev1.TaintEffectNoSchedule},
					{Key: "node-role.kubernetes.io/control-plane", Effect: corev1.TaintEffectNoSchedule},
					{Key: corev1.TaintNodeUnreachable, Effect: corev1.TaintEffectNoExecute},
				}
			}),
			want: NodeState{
				Exists:        true,
				Ready:         true,
				Unschedulable: true,
				Problems: []string{
					"MemoryPressure",
					"PIDPressure",
					"taint node.kubernetes.io/unreachable:NoExecute",
				},
			},
		},
		{
			name: "kubelet version",
			node: node("n1", true, false, func(n *corev1.Node) { n.Status.NodeInfo.KubeletVersion = "v1.35.1" }),
			want: NodeState{Exists: true, Ready: true, KubeletVersion: "v1.35.1"},
		},
		{
			name: "kubelet version with a suffix",
			node: node("n1", true, false, func(n *corev1.Node) { n.Status.NodeInfo.KubeletVersion = "v1.35.1-rc.0+abc" }),
			want: NodeState{Exists: true, Ready: true, KubeletVersion: "v1.35.1"},
		},
		{
			name: "kubelet version that does not parse",
			node: node("n1", true, false, func(n *corev1.Node) { n.Status.NodeInfo.KubeletVersion = "unknown" }),
			want: NodeState{Exists: true, Ready: true},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var objs []client.Object
			if tt.node != nil {
				objs = append(objs, tt.node)
			}
			k, _ := newTestCluster(t, nil, objs...)
			got, err := k.Node(context.Background(), "n1")
			require.NoError(t, err)
			assert.Equal(t, got, tt.want)
		})
	}
}

func TestUnavailableNodes(t *testing.T) {
	k, _ := newTestCluster(t, nil,
		node("c", false, false),
		node("a", true, true),
		node("b", true, false),
		node("d", false, true),
	)
	got, err := k.UnavailableNodes(context.Background())
	require.NoError(t, err)
	assert.Equal(t, got, []string{"a", "c", "d"})
}

func TestCordon(t *testing.T) {
	tests := []struct {
		name        string
		cordoned    bool
		wantAlready bool
	}{
		{name: "schedulable", cordoned: false, wantAlready: false},
		{name: "already cordoned", cordoned: true, wantAlready: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			k, c := newTestCluster(t, nil, node("n1", true, tt.cordoned))

			already, err := k.Cordon(ctx, "n1")
			require.NoError(t, err)
			assert.Equal(t, already, tt.wantAlready)

			already, err = k.Cordon(ctx, "n1")
			require.NoError(t, err)
			assert.True(t, already)

			var n corev1.Node
			require.NoError(t, c.Get(ctx, client.ObjectKey{Name: "n1"}, &n))
			assert.True(t, n.Spec.Unschedulable)

			require.NoError(t, k.Uncordon(ctx, "n1"))
			require.NoError(t, k.Uncordon(ctx, "n1"))
			require.NoError(t, c.Get(ctx, client.ObjectKey{Name: "n1"}, &n))
			assert.False(t, n.Spec.Unschedulable)
		})
	}
}

func TestCordonMissingNode(t *testing.T) {
	k, _ := newTestCluster(t, nil)
	_, err := k.Cordon(context.Background(), "n1")
	assert.Error(t, err)
}

type podOpt func(*corev1.Pod)

func pod(name string, opts ...podOpt) *corev1.Pod {
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns"},
		Spec:       corev1.PodSpec{NodeName: "n1"},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	for _, o := range opts {
		o(p)
	}
	return p
}

func ownedBy(kind string) podOpt {
	return func(p *corev1.Pod) {
		ctrl := true
		p.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: "apps/v1", Kind: kind, Name: "owner", UID: "u", Controller: &ctrl,
		}}
	}
}

func onNode(n string) podOpt { return func(p *corev1.Pod) { p.Spec.NodeName = n } }

func phase(ph corev1.PodPhase) podOpt { return func(p *corev1.Pod) { p.Status.Phase = ph } }

func labels(k, v string) podOpt {
	return func(p *corev1.Pod) { p.Labels = map[string]string{k: v} }
}

func mirror(p *corev1.Pod) {
	p.Annotations = map[string]string{corev1.MirrorPodAnnotationKey: "x"}
}

// refuseEviction answers every eviction of the named pods with 429.
func refuseEviction(names ...string) *interceptor.Funcs {
	return &interceptor.Funcs{
		SubResourceCreate: func(ctx context.Context, c client.Client, sub string, obj, subObj client.Object, opts ...client.SubResourceCreateOption) error {
			for _, n := range names {
				if sub == "eviction" && obj.GetName() == n {
					return apierrors.NewTooManyRequests("Cannot evict pod as it would violate the pod's disruption budget.", 10)
				}
			}
			return c.SubResource(sub).Create(ctx, obj, subObj, opts...)
		},
	}
}

func TestDrainStep(t *testing.T) {
	tests := []struct {
		name      string
		pods      []client.Object
		funcs     *interceptor.Funcs
		want      DrainResult
		wantAfter DrainResult
		wantLeft  []string
	}{
		{
			name: "empty node",
			want: DrainResult{Done: true}, wantAfter: DrainResult{Done: true},
		},
		{
			name: "skips daemonset, mirror, completed and other nodes",
			pods: []client.Object{
				pod("ds", ownedBy("DaemonSet")),
				pod("mirror", mirror),
				pod("done", ownedBy("ReplicaSet"), phase(corev1.PodSucceeded)),
				pod("failed", phase(corev1.PodFailed)),
				pod("elsewhere", ownedBy("ReplicaSet"), onNode("n2")),
			},
			want:      DrainResult{Done: true},
			wantAfter: DrainResult{Done: true},
			wantLeft:  []string{"done", "ds", "elsewhere", "failed", "mirror"},
		},
		{
			name:      "evicts managed pods and is done once they are gone",
			pods:      []client.Object{pod("a", ownedBy("ReplicaSet")), pod("b", ownedBy("StatefulSet"))},
			want:      DrainResult{Remaining: 2},
			wantAfter: DrainResult{Done: true},
		},
		{
			name: "unmanaged pod is blocked and never evicted",
			pods: []client.Object{pod("bare")},
			want: DrainResult{Remaining: 1, BlockedBy: []string{"ns/bare: unmanaged pod"}},
			wantAfter: DrainResult{
				Remaining: 1, BlockedBy: []string{"ns/bare: unmanaged pod"},
			},
			wantLeft: []string{"bare"},
		},
		{
			name:  "disruption budget blocks",
			pods:  []client.Object{pod("a", ownedBy("ReplicaSet")), pod("pdb", ownedBy("ReplicaSet"))},
			funcs: refuseEviction("pdb"),
			want: DrainResult{
				Remaining: 2, BlockedBy: []string{"ns/pdb: disruption budget"},
			},
			wantAfter: DrainResult{
				Remaining: 1, BlockedBy: []string{"ns/pdb: disruption budget"},
			},
			wantLeft: []string{"pdb"},
		},
		{
			name:  "virt-launcher refused while migrating",
			pods:  []client.Object{pod("virt-launcher-vm1", ownedBy("VirtualMachineInstance"), labels("kubevirt.io", "virt-launcher"))},
			funcs: refuseEviction("virt-launcher-vm1"),
			want: DrainResult{
				Remaining: 1, Migrating: []string{"ns/virt-launcher-vm1: migrating"},
			},
			wantAfter: DrainResult{
				Remaining: 1, Migrating: []string{"ns/virt-launcher-vm1: migrating"},
			},
			wantLeft: []string{"virt-launcher-vm1"},
		},
		{
			name: "eviction of a vanished pod counts as gone",
			pods: []client.Object{pod("gone", ownedBy("ReplicaSet"))},
			funcs: &interceptor.Funcs{
				SubResourceCreate: func(context.Context, client.Client, string, client.Object, client.Object, ...client.SubResourceCreateOption) error {
					return apierrors.NewNotFound(corev1.Resource("pods"), "gone")
				},
			},
			want:      DrainResult{Done: true},
			wantAfter: DrainResult{Done: true},
			wantLeft:  []string{"gone"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			k, c := newTestCluster(t, tt.funcs, tt.pods...)

			got, err := k.DrainStep(ctx, "n1")
			require.NoError(t, err)
			assert.Equal(t, got, tt.want)

			got, err = k.DrainStep(ctx, "n1")
			require.NoError(t, err)
			assert.Equal(t, got, tt.wantAfter)

			var pods corev1.PodList
			require.NoError(t, c.List(ctx, &pods))
			var left []string
			for _, p := range pods.Items {
				left = append(left, p.Name)
			}
			slices.Sort(left)
			assert.Equal(t, left, tt.wantLeft)
		})
	}
}

func TestDrainStepWaitsForTerminatingPod(t *testing.T) {
	now := metav1.Now()
	p := pod("terminating", ownedBy("ReplicaSet"), func(p *corev1.Pod) {
		p.DeletionTimestamp = &now
		p.Finalizers = []string{"example.com/hold"}
	})
	evicted := false
	funcs := &interceptor.Funcs{
		SubResourceCreate: func(context.Context, client.Client, string, client.Object, client.Object, ...client.SubResourceCreateOption) error {
			evicted = true
			return nil
		},
	}
	k, _ := newTestCluster(t, funcs, p)
	got, err := k.DrainStep(context.Background(), "n1")
	require.NoError(t, err)
	assert.Equal(t, got, DrainResult{Remaining: 1})
	assert.False(t, evicted)
}

func TestDrainStepError(t *testing.T) {
	funcs := &interceptor.Funcs{
		SubResourceCreate: func(context.Context, client.Client, string, client.Object, client.Object, ...client.SubResourceCreateOption) error {
			return apierrors.NewInternalError(assertErr("boom"))
		},
	}
	k, _ := newTestCluster(t, funcs, pod("a", ownedBy("ReplicaSet")))
	_, err := k.DrainStep(context.Background(), "n1")
	assert.Error(t, err)
}

type assertErr string

func (e assertErr) Error() string { return string(e) }

func deployment(name string, ready int32, lbls map[string]string) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "apps", Labels: lbls},
		Status:     appsv1.DeploymentStatus{ReadyReplicas: ready},
	}
}

func TestRunChecks(t *testing.T) {
	objs := []client.Object{
		deployment("web", 2, map[string]string{"tier": "front"}),
		deployment("api", 1, map[string]string{"tier": "front"}),
		deployment("db", 0, map[string]string{"tier": "back"}),
		node("n1", true, false),
	}
	named := func(name, expr string) v1alpha1.HealthCheck {
		return v1alpha1.HealthCheck{APIVersion: "apps/v1", Kind: "Deployment", Namespace: "apps", Name: name, Expr: expr}
	}
	selected := func(sel map[string]string, expr string) v1alpha1.HealthCheck {
		return v1alpha1.HealthCheck{
			APIVersion: "apps/v1", Kind: "Deployment",
			LabelSelector: &metav1.LabelSelector{MatchLabels: sel}, Expr: expr,
		}
	}
	tests := []struct {
		name        string
		check       v1alpha1.HealthCheck
		wantPassed  bool
		wantCheck   string
		wantMessage string
	}{
		{
			name:        "named object passes",
			check:       named("web", "object.status.readyReplicas >= 1"),
			wantPassed:  true,
			wantCheck:   "Deployment/apps/web",
			wantMessage: "expression is true for 1 object(s)",
		},
		{
			name:        "named object fails",
			check:       named("db", "has(object.status.readyReplicas) && object.status.readyReplicas >= 1"),
			wantCheck:   "Deployment/apps/db",
			wantMessage: "expression is false for apps/db",
		},
		{
			name:        "missing object",
			check:       named("nope", "true"),
			wantCheck:   "Deployment/apps/nope",
			wantMessage: "no object matched",
		},
		{
			name:        "label selector passes for every match",
			check:       selected(map[string]string{"tier": "front"}, "object.status.readyReplicas >= 1"),
			wantPassed:  true,
			wantCheck:   "Deployment/tier=front",
			wantMessage: "expression is true for 2 object(s)",
		},
		{
			name:        "label selector fails on one match",
			check:       selected(map[string]string{"tier": "front"}, "object.status.readyReplicas >= 2"),
			wantCheck:   "Deployment/tier=front",
			wantMessage: "expression is false for apps/api",
		},
		{
			name:        "label selector without match",
			check:       selected(map[string]string{"tier": "none"}, "true"),
			wantCheck:   "Deployment/tier=none",
			wantMessage: "no object matched",
		},
		{
			name: "cluster-scoped core kind",
			check: v1alpha1.HealthCheck{
				APIVersion: "v1", Kind: "Node", Name: "n1",
				Expr: `object.status.conditions.exists(c, c.type == "Ready" && c.status == "True")`,
			},
			wantPassed:  true,
			wantCheck:   "Node/n1",
			wantMessage: "expression is true for 1 object(s)",
		},
		{
			name:        "non-bool result",
			check:       named("web", "object.metadata.name"),
			wantCheck:   "Deployment/apps/web",
			wantMessage: "expression returned string, not bool, for apps/web",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			k, _ := newTestCluster(t, nil, objs...)
			got, err := k.RunChecks(context.Background(), []v1alpha1.HealthCheck{tt.check})
			require.NoError(t, err)
			require.Len(t, got, 1)
			assert.Equal(t, got[0], CheckResult{Check: tt.wantCheck, Passed: tt.wantPassed, Message: tt.wantMessage})
		})
	}
}

func TestRunChecksErrors(t *testing.T) {
	tests := []struct {
		name  string
		check v1alpha1.HealthCheck
		want  string
	}{
		{
			name:  "compile error",
			check: v1alpha1.HealthCheck{APIVersion: "apps/v1", Kind: "Deployment", Expr: "object.status. =="},
			want:  "compiling expression",
		},
		{
			name:  "missing field",
			check: v1alpha1.HealthCheck{APIVersion: "apps/v1", Kind: "Deployment", Namespace: "apps", Name: "web", Expr: "object.nope == 1"},
			want:  "evaluating against apps/web",
		},
		{
			name:  "cost limit",
			check: v1alpha1.HealthCheck{APIVersion: "apps/v1", Kind: "Deployment", Namespace: "apps", Name: "web", Expr: "[1,2,3,4,5,6,7,8,9,10].all(a, [1,2,3,4,5,6,7,8,9,10].all(b, [1,2,3,4,5,6,7,8,9,10].all(c, [1,2,3,4,5,6,7,8,9,10].all(d, [1,2,3,4,5,6,7,8,9,10].all(e, [1,2,3,4,5,6,7,8,9,10].all(f, a+b+c+d+e+f > 0))))))"},
			want:  "cost limit",
		},
		{
			name:  "bad apiVersion",
			check: v1alpha1.HealthCheck{APIVersion: "a/b/c", Kind: "Deployment", Expr: "true"},
			want:  "parsing apiVersion",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			k, _ := newTestCluster(t, nil, deployment("web", 1, nil))
			got, err := k.RunChecks(context.Background(), []v1alpha1.HealthCheck{tt.check})
			require.NoError(t, err)
			require.Len(t, got, 1)
			assert.False(t, got[0].Passed)
			assert.Contains(t, got[0].Message, tt.want)
		})
	}
}

func TestRestConfig(t *testing.T) {
	const kubeconfig = `apiVersion: v1
kind: Config
clusters:
- name: c
  cluster:
    server: https://example.invalid:6443
%s
contexts:
- name: c
  context: {cluster: c, user: u}
current-context: c
users:
- name: u
  user:
%s
`
	tests := []struct {
		name    string
		cluster string
		user    string
		wantErr string
	}{
		{name: "token", user: "    token: abc"},
		{name: "insecure", cluster: "    insecure-skip-tls-verify: true", user: "    token: abc", wantErr: "TLS verification"},
		{name: "exec plugin", user: "    exec: {apiVersion: client.authentication.k8s.io/v1, command: /bin/true}", wantErr: "exec"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &factory{}
			cfg, err := f.restConfig([]byte(fmt.Sprintf(kubeconfig, tt.cluster, tt.user)))
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, cfg.Timeout, requestTimeout)
		})
	}

	t.Run("nil without in-cluster config", func(t *testing.T) {
		_, err := (&factory{}).restConfig(nil)
		assert.Error(t, err)
	})
}
