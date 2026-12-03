//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	talosclient "github.com/siderolabs/talos/pkg/machinery/client"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	utilversion "k8s.io/apimachinery/pkg/util/version"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
	"github.com/containdk/talos-machineconfig-controller/pkg/machineconfig"
)

// talosClients holds one Talos client per node, each talking to that node
// directly, so a node that reboots fails only its own calls.
type talosClients map[string]*talosclient.Client

func newTalosClients(t *testing.T) talosClients {
	t.Helper()
	out := talosClients{}
	for _, n := range env.nodes {
		// The connection is made on the first call and again after a reboot.
		c, err := talosclient.New(context.Background(),
			talosclient.WithConfigFromFile(env.talosconfig), talosclient.WithEndpoints(n.IP))
		require.NoError(t, err)
		out[n.Name] = c
	}
	t.Cleanup(func() {
		for _, c := range out {
			_ = c.Close()
		}
	})
	return out
}

// etcdHealthy reports whether the node's etcd member answers with a leader
// and no errors.
func (tc talosClients) etcdHealthy(ctx context.Context, n node) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	resp, err := tc[n.Name].EtcdStatus(ctx)
	if err != nil {
		return err
	}
	msgs := resp.GetMessages()
	if len(msgs) == 0 {
		return fmt.Errorf("etcd on %s returned no status", n.Name)
	}
	st := msgs[0].GetMemberStatus()
	if errs := st.GetErrors(); len(errs) > 0 {
		return fmt.Errorf("etcd on %s reports %s", n.Name, strings.Join(errs, "; "))
	}
	if st.GetLeader() == 0 {
		return fmt.Errorf("etcd on %s has no leader", n.Name)
	}
	return nil
}

// healthyMembers counts the control planes whose etcd member is healthy.
func (tc talosClients) healthyMembers(ctx context.Context) int {
	healthy := 0
	for _, n := range env.controlPlaneNodes() {
		if tc.etcdHealthy(ctx, n) == nil {
			healthy++
		}
	}
	return healthy
}

// disruptive are the phases in which a node is out of service.
var disruptive = []v1alpha1.NodePhase{
	v1alpha1.NodeDraining, v1alpha1.NodeStaging, v1alpha1.NodeUpgrading,
	v1alpha1.NodeRebooting, v1alpha1.NodeRecovering,
}

// beforeReboot are the disruptive phases in which etcd still runs on a
// control plane.
var beforeReboot = []v1alpha1.NodePhase{v1alpha1.NodeDraining, v1alpha1.NodeStaging, v1alpha1.NodeUpgrading}

// rolloutMonitor watches a rollout from outside the controller every few
// seconds: the boots of each node, how many nodes are out of service at
// once, the handovers recorded, and etcd while a control plane is disrupted.
// It reads through the Kubernetes and Talos APIs and skips what does not
// answer, so it keeps running through the outages the scenarios cause.
type rolloutMonitor struct {
	talos  talosClients
	cancel context.CancelFunc
	done   chan struct{}

	mu sync.Mutex
	// boots lists the boot IDs each node reported, in order, once each.
	boots map[string][]string
	// mostDisrupted is the most nodes seen in a disruptive phase at once.
	mostDisrupted int
	disruptedNote string
	// handovers are the handover records seen, the last state of each.
	handovers []v1alpha1.Handover
	// etcdBefore is how many members were healthy when a control plane was
	// first seen disrupted, before its reboot.
	etcdBefore map[string]int
	// etcdLeast is the fewest healthy members seen while a control plane
	// was disrupted; -1 until one was.
	etcdLeast int
}

func startRolloutMonitor(t *testing.T) *rolloutMonitor {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	m := &rolloutMonitor{
		talos:      newTalosClients(t),
		cancel:     cancel,
		done:       make(chan struct{}),
		boots:      map[string][]string{},
		etcdBefore: map[string]int{},
		etcdLeast:  -1,
	}
	go func() {
		defer close(m.done)
		for {
			m.observe(ctx)
			select {
			case <-ctx.Done():
				return
			case <-time.After(3 * time.Second):
			}
		}
	}()
	t.Cleanup(m.stop)
	return m
}

func (m *rolloutMonitor) stop() {
	m.cancel()
	<-m.done
}

func (m *rolloutMonitor) observe(ctx context.Context) {
	rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var nodes corev1.NodeList
	if err := env.kube.List(rctx, &nodes); err == nil {
		m.mu.Lock()
		for _, n := range nodes.Items {
			id := n.Status.NodeInfo.BootID
			if seen := m.boots[n.Name]; id != "" && (len(seen) == 0 || seen[len(seen)-1] != id) {
				m.boots[n.Name] = append(seen, id)
			}
		}
		m.mu.Unlock()
	}

	var set v1alpha1.MachineConfigSet
	if err := env.kube.Get(rctx, types.NamespacedName{Namespace: controllerNamespace, Name: objectName}, &set); err != nil {
		return
	}
	var out []string
	cpDisrupted := ""
	for _, n := range set.Status.Nodes {
		if !slices.Contains(disruptive, n.Phase) {
			continue
		}
		out = append(out, n.Name+" "+string(n.Phase))
		if n.Role == string(machineconfig.RoleControlPlane) {
			cpDisrupted = n.Name
		}
	}
	var healthy int
	firstSight := false
	if cpDisrupted != "" {
		healthy = m.talos.healthyMembers(ctx)
		if healthy < 2 {
			// A member reports no leader for a moment while etcd elects one,
			// as when the rebooting member gives up leadership; look again.
			time.Sleep(3 * time.Second)
			healthy = m.talos.healthyMembers(ctx)
		}
		m.mu.Lock()
		_, seen := m.etcdBefore[cpDisrupted]
		m.mu.Unlock()
		if !seen {
			firstSight = true
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if len(out) > m.mostDisrupted {
		m.mostDisrupted, m.disruptedNote = len(out), strings.Join(out, ", ")
	}
	if cpDisrupted != "" {
		if m.etcdLeast < 0 || healthy < m.etcdLeast {
			m.etcdLeast = healthy
		}
		if firstSight {
			before := -1
			if slices.Contains(beforeReboot, nodeStatus(&set, cpDisrupted).Phase) {
				before = healthy
			}
			m.etcdBefore[cpDisrupted] = before
		}
	}
	if r := set.Status.Rollout; r != nil && r.Handover != nil {
		h := *r.Handover.DeepCopy()
		i := slices.IndexFunc(m.handovers, func(o v1alpha1.Handover) bool {
			return o.Node == h.Node && o.RecordedAt.Equal(&h.RecordedAt)
		})
		if i < 0 {
			m.handovers = append(m.handovers, h)
		} else {
			m.handovers[i] = h
		}
	}
}

// snapshot returns copies of what the monitor recorded.
func (m *rolloutMonitor) snapshot() (boots map[string][]string, handovers []v1alpha1.Handover, etcdBefore map[string]int, etcdLeast, mostDisrupted int, note string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	boots = map[string][]string{}
	for k, v := range m.boots {
		boots[k] = slices.Clone(v)
	}
	return boots, slices.Clone(m.handovers), maps.Clone(m.etcdBefore), m.etcdLeast, m.mostDisrupted, m.disruptedNote
}

// componentVersions are the Kubernetes versions the cluster runs, by node.
type componentVersions struct {
	apiServers         map[string]string // what each API server serves, of those that answered
	kubelets           map[string]string
	controllerManagers map[string]string
	schedulers         map[string]string
}

// readVersions asks every API server for its version directly, and reads the
// kubelets from the nodes and the controller managers and schedulers from
// their running containers. ok is false when the Kubernetes API did not
// answer for the nodes or pods.
func readVersions(t *testing.T) (componentVersions, bool) {
	t.Helper()
	v := componentVersions{apiServers: map[string]string{}, kubelets: map[string]string{}, controllerManagers: map[string]string{}, schedulers: map[string]string{}}
	base, err := clientcmd.BuildConfigFromFlags("", env.kubeconfig)
	require.NoError(t, err)
	for _, n := range env.controlPlaneNodes() {
		cfg := rest.CopyConfig(base)
		cfg.Host = "https://" + n.IP + ":6443"
		// The API server's certificate names the service, not every address.
		cfg.ServerName = "kubernetes"
		cfg.Timeout = 5 * time.Second
		dc, err := discovery.NewDiscoveryClientForConfig(cfg)
		require.NoError(t, err)
		if info, err := dc.ServerVersion(); err == nil {
			v.apiServers[n.Name] = info.GitVersion
		}
	}

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	var nodes corev1.NodeList
	if err := env.kube.List(ctx, &nodes); err != nil {
		return v, false
	}
	for _, n := range nodes.Items {
		v.kubelets[n.Name] = n.Status.NodeInfo.KubeletVersion
	}
	for component, into := range map[string]map[string]string{"kube-controller-manager": v.controllerManagers, "kube-scheduler": v.schedulers} {
		var pods corev1.PodList
		if err := env.kube.List(ctx, &pods, client.InNamespace("kube-system"), client.MatchingLabels{"k8s-app": component}); err != nil {
			return v, false
		}
		for _, p := range pods.Items {
			for _, c := range p.Status.ContainerStatuses {
				if c.State.Running == nil {
					continue
				}
				if tag := componentTag.FindStringSubmatch(c.Image); tag != nil {
					into[p.Spec.NodeName] = tag[1]
				}
			}
		}
	}
	return v, true
}

var componentTag = regexp.MustCompile(`:(v\d+\.\d+\.\d+)`)

// skewProblems lists every kubelet, controller manager and scheduler newer
// than an API server that answered. Each is compared with the oldest API
// server, which is stricter than the version skew policy needs: the kubelets
// reach every API server through KubePrism.
func (v componentVersions) skewProblems() []string {
	var oldest *utilversion.Version
	oldestOn := ""
	for node, s := range v.apiServers {
		ver, err := utilversion.ParseGeneric(s)
		if err != nil {
			return []string{fmt.Sprintf("API server on %s reports %q: %v", node, s, err)}
		}
		if oldest == nil || ver.LessThan(oldest) {
			oldest, oldestOn = ver, node
		}
	}
	if oldest == nil {
		return nil
	}
	var out []string
	for kind, versions := range map[string]map[string]string{"kubelet": v.kubelets, "kube-controller-manager": v.controllerManagers, "kube-scheduler": v.schedulers} {
		for node, s := range versions {
			ver, err := utilversion.ParseGeneric(s)
			if err != nil {
				out = append(out, fmt.Sprintf("%s on %s reports %q: %v", kind, node, s, err))
				continue
			}
			if oldest.LessThan(ver) {
				out = append(out, fmt.Sprintf("%s on %s runs %s, newer than the API server %s on %s", kind, node, s, oldest, oldestOn))
			}
		}
	}
	slices.Sort(out)
	return out
}

func (v componentVersions) String() string {
	return fmt.Sprintf("API servers %v, kubelets %v, controller managers %v, schedulers %v", v.apiServers, v.kubelets, v.controllerManagers, v.schedulers)
}
