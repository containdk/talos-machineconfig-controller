//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/api/common"
	"github.com/siderolabs/talos/pkg/machinery/constants"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
)

const (
	apiBlockNamespace = "e2e-apiblock"
	// apiBlockControl is the file in the artifact directory whose presence
	// makes the agents block the API.
	apiBlockControl = "apiblock"
	controllerName  = "talos-machineconfig-controller"
	// leaderLease is the controller's leader-election Lease.
	leaderLease = "talos-machineconfig-controller.netic.dk"
	// electionPolicy names the admission policy that keeps a new leader
	// from being elected.
	electionPolicy = "e2e-no-new-leader"
)

// startAPIBlockAgents runs the agent from test/e2e/apiblock on every control
// plane. It blocks nothing until cutAPI writes the control file.
//
// The outage is made on the nodes, not on the test's side, so that the
// controller's replicas and every kubelet lose the API too, and it drops
// packets to port 6443 instead of stopping kube-apiserver or etcd: Talos
// offers no call that stops a static pod, and etcd has to come out of the
// outage as it went in.
func startAPIBlockAgents(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	labels := map[string]string{"app": "e2e-apiblock"}
	objects := []client.Object{
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: apiBlockNamespace, Labels: map[string]string{
			// hostNetwork and NET_ADMIN, to drop packets on the node.
			"pod-security.kubernetes.io/enforce": "privileged",
		}}},
		&appsv1.DaemonSet{
			ObjectMeta: metav1.ObjectMeta{Namespace: apiBlockNamespace, Name: "apiblock"},
			Spec: appsv1.DaemonSetSpec{
				Selector: &metav1.LabelSelector{MatchLabels: labels},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: labels},
					Spec: corev1.PodSpec{
						HostNetwork:                   true,
						NodeSelector:                  map[string]string{"node-role.kubernetes.io/control-plane": ""},
						Tolerations:                   []corev1.Toleration{{Operator: corev1.TolerationOpExists}},
						TerminationGracePeriodSeconds: ptr.To(int64(10)),
						Containers: []corev1.Container{{
							Name:  "apiblock",
							Image: fmt.Sprintf("%s/%s:%s", env.registryHost(), apiBlockImage, imageTag),
							Env: []corev1.EnvVar{{
								Name:  "CONTROL_URL",
								Value: fmt.Sprintf("http://%s:%d/%s", env.gateway, env.artifactPort, apiBlockControl),
							}},
							SecurityContext: &corev1.SecurityContext{
								Capabilities: &corev1.Capabilities{Add: []corev1.Capability{"NET_ADMIN"}},
							},
						}},
					},
				},
			},
		},
	}
	for _, o := range objects {
		if err := env.kube.Create(ctx, o); err != nil && !apierrors.IsAlreadyExists(err) {
			require.NoError(t, err, "create %T", o)
		}
	}
	require.Eventually(t, func() bool {
		var ds appsv1.DaemonSet
		if env.kube.Get(ctx, types.NamespacedName{Namespace: apiBlockNamespace, Name: "apiblock"}, &ds) != nil {
			return false
		}
		return int(ds.Status.NumberReady) == len(env.controlPlaneNodes())
	}, 5*time.Minute, 5*time.Second, "an API block agent runs on every control plane")
}

func apiBlockFile() string { return filepath.Join(env.artifactDir(), apiBlockControl) }

// cutAPI makes every control plane drop the Kubernetes API's traffic and
// returns once the API no longer answers the test.
func cutAPI(t *testing.T) {
	t.Helper()
	require.NoError(t, os.WriteFile(apiBlockFile(), []byte("on\n"), 0o644))
	t.Cleanup(func() { _ = os.Remove(apiBlockFile()) })
	require.Eventually(t, func() bool { return !apiAnswers(t) }, 2*time.Minute, 2*time.Second, "the Kubernetes API still answers")
	t.Log("the Kubernetes API is cut")
}

// restoreAPI ends the outage and returns once the API answers again.
func restoreAPI(t *testing.T) {
	t.Helper()
	require.NoError(t, os.Remove(apiBlockFile()))
	require.Eventually(t, func() bool { return apiAnswers(t) }, 3*time.Minute, 2*time.Second, "the Kubernetes API does not answer again")
	t.Log("the Kubernetes API answers again")
}

func apiAnswers(t *testing.T) bool {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	return env.kube.Get(ctx, types.NamespacedName{Name: metav1.NamespaceDefault}, &corev1.Namespace{}) == nil
}

// replicaPods returns the controller's running and ready pods.
func replicaPods(t *testing.T) []corev1.Pod {
	t.Helper()
	var pods corev1.PodList
	require.NoError(t, env.kube.List(t.Context(), &pods, client.InNamespace(controllerNamespace),
		client.MatchingLabels{"app.kubernetes.io/name": controllerName}))
	var out []corev1.Pod
	for _, p := range pods.Items {
		if p.DeletionTimestamp == nil && podReady(&p) {
			out = append(out, p)
		}
	}
	return out
}

func podReady(p *corev1.Pod) bool {
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodReady {
			return p.Status.Phase == corev1.PodRunning && c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// leaderHolder returns the leader-election Lease's holder, the pod name and
// a process suffix, or "" while no replica leads.
func leaderHolder(t *testing.T) string {
	t.Helper()
	var lease coordinationv1.Lease
	require.NoError(t, env.kube.Get(t.Context(), types.NamespacedName{Namespace: controllerNamespace, Name: leaderLease}, &lease))
	return ptr.Deref(lease.Spec.HolderIdentity, "")
}

// leaderNode returns the node the leading replica runs on, or "".
func leaderNode(t *testing.T) string {
	t.Helper()
	pod, _, _ := strings.Cut(leaderHolder(t), "_")
	for _, p := range replicaPods(t) {
		if p.Name == pod {
			return p.Spec.NodeName
		}
	}
	return ""
}

func nodeByName(t *testing.T, name string) node {
	t.Helper()
	for _, n := range env.nodes {
		if n.Name == name {
			return n
		}
	}
	require.Failf(t, "unknown node", "no node is named %q", name)
	return node{}
}

// killReplica stops the running controller container on a node through the
// Talos API, which answers while the Kubernetes API does not. Talos sends it
// SIGTERM; the kubelet then starts a new container in the same pod, a new
// process with a new identity. It returns the container's ID.
func killReplica(t *testing.T, tc talosClients, n node) string {
	t.Helper()
	var id, internal string
	require.Eventually(t, func() bool {
		id, internal = runningController(t, tc, n)
		return id != ""
	}, 2*time.Minute, 2*time.Second, "no controller container runs on %s", n.Name)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	require.NoError(t, tc[n.Name].Restart(ctx, constants.K8sContainerdNamespace, common.ContainerDriver_CRI, id), "kill %s", id)
	t.Logf("killed the controller container %s on %s", id, n.Name)
	return internal
}

// runningController returns the display and internal ID of the controller
// container running on a node, or "".
func runningController(t *testing.T, tc talosClients, n node) (string, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	resp, err := tc[n.Name].Containers(ctx, constants.K8sContainerdNamespace, common.ContainerDriver_CRI)
	if err != nil {
		return "", ""
	}
	for _, m := range resp.GetMessages() {
		for _, c := range m.GetContainers() {
			if c.GetId() != c.GetPodId() && c.GetName() == "controller" && c.GetStatus() == "CONTAINER_RUNNING" &&
				strings.HasPrefix(c.GetPodId(), controllerNamespace+"/"+controllerName+"-") {
				return c.GetId(), c.GetInternalId()
			}
		}
	}
	return "", ""
}

// killReplicas kills the controller on each of the nodes and waits until no
// killed container runs any more.
func killReplicas(t *testing.T, tc talosClients, nodes []node) {
	t.Helper()
	killed := map[string]string{}
	for _, n := range nodes {
		killed[n.Name] = killReplica(t, tc, n)
	}
	require.Eventually(t, func() bool {
		for _, n := range nodes {
			if _, internal := runningController(t, tc, n); internal == killed[n.Name] {
				return false
			}
		}
		return true
	}, time.Minute, 2*time.Second, "a killed controller container still runs")
}

// replicaNodes returns the nodes the controller's replicas run on.
func replicaNodes(t *testing.T) []node {
	t.Helper()
	var pods []corev1.Pod
	require.Eventually(t, func() bool {
		pods = replicaPods(t)
		return len(pods) == env.replicas()
	}, 2*time.Minute, 2*time.Second, "%d ready controller replicas", env.replicas())
	out := make([]node, 0, len(pods))
	for _, p := range pods {
		out = append(out, nodeByName(t, p.Spec.NodeName))
	}
	return out
}

// placeLeader makes the replica on target lead: it moves the standby there
// when no replica runs on target, then kills the leader until the replica
// on target holds the election lease. Call it only while no node is in the
// middle of a disruption, or while the rollout is held.
func placeLeader(t *testing.T, tc talosClients, target node) {
	t.Helper()
	ctx := t.Context()
	onTarget := func() bool {
		for _, p := range replicaPods(t) {
			if p.Spec.NodeName == target.Name {
				return true
			}
		}
		return false
	}
	for attempt := 0; !onTarget(); attempt++ {
		require.Less(t, attempt, 3, "no replica gets to %s", target.Name)
		lead, _, _ := strings.Cut(leaderHolder(t), "_")
		for _, p := range replicaPods(t) {
			if p.Name != lead {
				// Anti-affinity keeps the replacement off the leader's node,
				// and usually off this pod's while it terminates.
				require.NoError(t, env.kube.Delete(ctx, &p))
			}
		}
		require.Eventually(t, func() bool { return len(replicaPods(t)) == env.replicas() },
			5*time.Minute, 5*time.Second, "two ready replicas again")
	}
	for attempt := 0; leaderNode(t) != target.Name; attempt++ {
		require.Less(t, attempt, 5, "the replica on %s does not take the lead", target.Name)
		before := leaderHolder(t)
		killReplica(t, tc, nodeByName(t, leaderNode(t)))
		require.Eventually(t, func() bool {
			h := leaderHolder(t)
			return h != "" && h != before
		}, 2*time.Minute, 2*time.Second, "no new leader after killing %s", before)
	}
	t.Logf("the leader runs on %s: %s", target.Name, leaderHolder(t))
}

// blockElection keeps every replica from taking the leader-election Lease
// while it is in place. The leader still renews and releases it, so a
// handover is recorded and its successor cannot take over: without the
// policy the successor takes the released lease within one retry period,
// two seconds, which the test could not reliably step in before.
func blockElection(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	policy := &admissionv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: electionPolicy},
		Spec: admissionv1.ValidatingAdmissionPolicySpec{
			FailurePolicy: ptr.To(admissionv1.Fail),
			MatchConstraints: &admissionv1.MatchResources{
				ResourceRules: []admissionv1.NamedRuleWithOperations{{
					RuleWithOperations: admissionv1.RuleWithOperations{
						Operations: []admissionv1.OperationType{admissionv1.Update},
						Rule: admissionv1.Rule{
							APIGroups:   []string{"coordination.k8s.io"},
							APIVersions: []string{"v1"},
							Resources:   []string{"leases"},
						},
					},
				}},
			},
			MatchConditions: []admissionv1.MatchCondition{{
				Name:       "leader-election-lease",
				Expression: fmt.Sprintf("object.metadata.namespace == %q && object.metadata.name == %q", controllerNamespace, leaderLease),
			}},
			Validations: []admissionv1.Validation{{
				Expression: "!has(object.spec.holderIdentity) || object.spec.holderIdentity == '' || " +
					"(has(oldObject.spec.holderIdentity) && object.spec.holderIdentity == oldObject.spec.holderIdentity)",
				Message: "the end-to-end test keeps a new leader from being elected",
				Reason:  ptr.To(metav1.StatusReasonForbidden),
			}},
		},
	}
	binding := &admissionv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: electionPolicy},
		Spec: admissionv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        electionPolicy,
			ValidationActions: []admissionv1.ValidationAction{admissionv1.Deny},
		},
	}
	require.NoError(t, env.kube.Create(ctx, policy))
	require.NoError(t, env.kube.Create(ctx, binding))
	t.Cleanup(func() { allowElection(t) })
	// The API server loads a policy a moment after it is created.
	require.Eventually(t, func() bool { return electionRefused(t) }, time.Minute, 2*time.Second, "the admission policy does not refuse a new leader")
}

// allowElection removes the policy of blockElection. It runs from t.Cleanup
// too, where t.Context() is already cancelled.
func allowElection(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, o := range []client.Object{
		&admissionv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: electionPolicy}},
		&admissionv1.ValidatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: electionPolicy}},
	} {
		if err := env.kube.Delete(ctx, o); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("delete %T: %v", o, err)
		}
	}
}

// electionRefused tries, as a dry run, to give the leader-election Lease to
// another holder, and reports whether admission refused it.
func electionRefused(t *testing.T) bool {
	t.Helper()
	var lease coordinationv1.Lease
	if err := env.kube.Get(t.Context(), types.NamespacedName{Namespace: controllerNamespace, Name: leaderLease}, &lease); err != nil {
		return false
	}
	lease.Spec.HolderIdentity = ptr.To("e2e-probe")
	err := env.kube.Update(t.Context(), &lease, client.DryRunAll)
	return apierrors.IsForbidden(err)
}

// resume sets the resume annotation to a new value.
func resume(t *testing.T) {
	t.Helper()
	set := getSet(t)
	patch := client.MergeFrom(set.DeepCopy())
	if set.Annotations == nil {
		set.Annotations = map[string]string{}
	}
	set.Annotations[v1alpha1.AnnotationResume] = time.Now().UTC().Format(time.RFC3339Nano)
	require.NoError(t, env.kube.Patch(t.Context(), set, patch))
}

// clusterState is what a held rollout must leave alone.
type clusterState struct {
	versions      map[string]string // MachineConfig resource versions
	boots         map[string]string
	unschedulable map[string]bool
	phases        map[string]v1alpha1.NodePhase
}

func observeState(t *testing.T) clusterState {
	t.Helper()
	s := clusterState{versions: snapshotVersions(t), boots: map[string]string{}, unschedulable: map[string]bool{}, phases: map[string]v1alpha1.NodePhase{}}
	for _, n := range env.nodes {
		k := kubeNode(t, n.Name)
		s.boots[n.Name] = k.Status.NodeInfo.BootID
		s.unschedulable[n.Name] = k.Spec.Unschedulable
	}
	for _, n := range getSet(t).Status.Nodes {
		s.phases[n.Name] = n.Phase
	}
	return s
}

// waitForHold waits until the rollout is held and checks the reason.
func waitForHold(t *testing.T, reason string) *v1alpha1.RolloutHold {
	t.Helper()
	// A replica started during the outage may be in its restart back-off,
	// up to five minutes, before it runs again.
	set := waitForSet(t, 10*time.Minute, "the rollout to be held", func(s *v1alpha1.MachineConfigSet) bool {
		return s.Status.Rollout != nil && s.Status.Rollout.Hold != nil
	})
	hold := set.Status.Rollout.Hold
	require.Equal(t, reason, hold.Reason, "hold: %s", hold.Message)
	t.Logf("held with %s: %s", hold.Reason, hold.Message)
	return hold
}

// assertHeld watches for d that the rollout stays held, and then that no node
// was written, rebooted, cordoned or uncordoned since before, which was
// taken before the outage, and that no node changed phase while held.
func assertHeld(t *testing.T, d time.Duration, before clusterState) {
	t.Helper()
	held := observeState(t)
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		set := getSet(t)
		require.NotNil(t, set.Status.Rollout, "rollout status")
		require.NotNil(t, set.Status.Rollout.Hold, "the hold ended without a resume")
		time.Sleep(10 * time.Second)
	}
	after := observeState(t)
	assert.Equal(t, before.versions, after.versions, "MachineConfig versions")
	assert.Equal(t, before.boots, after.boots, "boot IDs")
	assert.Equal(t, before.unschedulable, after.unschedulable, "cordons")
	assert.True(t, maps.Equal(held.phases, after.phases), "node phases went from %v to %v while held", held.phases, after.phases)
}
