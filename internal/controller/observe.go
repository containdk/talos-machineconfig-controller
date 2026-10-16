package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
	"github.com/containdk/talos-machineconfig-controller/internal/kubernetes"
	"github.com/containdk/talos-machineconfig-controller/internal/rollout"
	"github.com/containdk/talos-machineconfig-controller/internal/talos"
	"github.com/containdk/talos-machineconfig-controller/pkg/machineconfig"
)

// observation is what one reconcile saw, plus the clients its actions use.
type observation struct {
	Nodes   map[string]rollout.Observation
	Cluster rollout.ClusterObservation
	// Addresses holds the Talos API address that answered for each node.
	Addresses map[string]string
	// Notes are per-node observation errors for the node's status message.
	Notes map[string]string

	Talos talos.Client
	// Kube is nil when the cluster's Kubernetes API client could not be built.
	Kube kubernetes.Cluster
}

func holderIdentity(set *v1alpha1.MachineConfigSet) string { return set.Namespace + "/" + set.Name }

func (r *MachineConfigSetReconciler) observe(ctx context.Context, set *v1alpha1.MachineConfigSet, tc *v1alpha1.TalosCluster, creds *credentials, ds *desiredState) (*observation, error) {
	log := ctrl.LoggerFrom(ctx)
	tcKey := client.ObjectKeyFromObject(tc)
	setKey := client.ObjectKeyFromObject(set)
	obs := &observation{
		Nodes:     map[string]rollout.Observation{},
		Addresses: map[string]string{},
		Notes:     map[string]string{},
	}

	tcl, err := r.clients.talosClient(ctx, r.Talos, tcKey, creds, tc.Spec.Context)
	if err != nil {
		return nil, &conditionError{Reason: ReasonTalosClientFailed, Message: fmt.Sprintf("Talos client for %s: %v", tc.Name, err), Retry: err}
	}
	obs.Talos = tcl

	kc, err := r.clients.kubeCluster(ctx, r.Kubernetes, tcKey, creds)
	if err != nil {
		log.Error(err, "building Kubernetes client", "cluster", tc.Name)
	}
	obs.Kube = kc

	previous := map[string]v1alpha1.NodeStatus{}
	for _, n := range set.Status.Nodes {
		previous[n.Name] = n
	}
	r.pruneDrains(setKey, set.Status.Nodes)

	for _, n := range ds.Nodes {
		o, addr, note, ok := r.observeNode(ctx, tcl, kc, n.Node, previous[n.Node.Name].Address, ds.Resolved[n.Node.Name])
		if note != "" {
			obs.Notes[n.Node.Name] = note
		}
		if addr != "" {
			obs.Addresses[n.Node.Name] = addr
		}
		if !ok {
			continue
		}
		r.mu.Lock()
		if d, found := r.drains[nodeKey{setKey, n.Node.Name}]; found {
			o.DrainDone, o.DrainBlockedBy, o.DrainMigrating = d.Done, d.BlockedBy, d.Migrating
			o.DrainAttachedVolumes = d.AttachedVolumes
		}
		r.mu.Unlock()
		obs.Nodes[n.Node.Name] = o
	}

	obs.Cluster = r.observeCluster(ctx, set, tc, ds, obs)
	return obs, nil
}

// observeNode returns the node's observation, the address that answered, a note
// for status, and whether the node counts as observed. A node whose Talos API
// answered with an error is left unobserved, so Decide does not act on it.
func (r *MachineConfigSetReconciler) observeNode(ctx context.Context, tcl talos.Client, kc kubernetes.Cluster, n machineconfig.Node, previousAddr string, desired []byte) (rollout.Observation, string, string, bool) {
	var o rollout.Observation
	o.EtcdMember = n.Role == machineconfig.RoleControlPlane

	// A node whose address changes answers on the old address until the new configuration is applied.
	addrs := []string{n.Address}
	if previousAddr != "" && previousAddr != n.Address {
		addrs = append(addrs, previousAddr)
	}
	var (
		actual []byte
		addr   string
		err    error
	)
	for _, a := range addrs {
		actual, err = tcl.MachineConfig(ctx, a)
		if err == nil || !errors.Is(err, talos.ErrUnreachable) {
			addr = a
			break
		}
	}
	if errors.Is(err, talos.ErrUnreachable) {
		r.observeKube(ctx, kc, n.Name, &o)
		return o, "", "Talos API unreachable", true
	}
	if err != nil {
		return o, addr, fmt.Sprintf("reading machine configuration: %v", err), false
	}
	o.TalosReachable, o.Address = true, addr

	res, err := r.Compare(desired, actual)
	if err != nil {
		return o, addr, fmt.Sprintf("comparing machine configuration: %v", err), false
	}
	o.InSync = res.InSync()
	o.NeedsReboot = res.RequiresReboot()
	o.RebootPaths = res.RebootPaths(maxRebootPaths)

	var notes []string
	if o.BootID, err = tcl.BootID(ctx, addr); err != nil {
		notes = append(notes, fmt.Sprintf("boot ID: %v", err))
	}
	if h, err := tcl.Health(ctx, addr); err != nil {
		notes = append(notes, fmt.Sprintf("health: %v", err))
	} else {
		o.TalosHealthy = h.Stage == "running" && h.Ready && len(h.UnhealthyServices) == 0
	}
	if o.EtcdMember {
		if o.EtcdHealthy, err = tcl.EtcdHealthy(ctx, addr); err != nil {
			notes = append(notes, fmt.Sprintf("etcd: %v", err))
		}
	}
	if note := r.observeKube(ctx, kc, n.Name, &o); note != "" {
		notes = append(notes, note)
	}
	return o, addr, strings.Join(notes, "; "), true
}

func (r *MachineConfigSetReconciler) observeKube(ctx context.Context, kc kubernetes.Cluster, name string, o *rollout.Observation) string {
	if kc == nil {
		return "Kubernetes API unavailable"
	}
	st, err := kc.Node(ctx, name)
	if err != nil {
		return fmt.Sprintf("Kubernetes node: %v", err)
	}
	o.KubeReady = st.Exists && st.Ready && len(st.Problems) == 0
	o.Unschedulable = st.Unschedulable
	return ""
}

func (r *MachineConfigSetReconciler) observeCluster(ctx context.Context, set *v1alpha1.MachineConfigSet, tc *v1alpha1.TalosCluster, ds *desiredState, obs *observation) rollout.ClusterObservation {
	log := ctrl.LoggerFrom(ctx)
	var c rollout.ClusterObservation

	// Without the Kubernetes API, assume every node is unavailable so the budget blocks disruption.
	c.Unavailable = allNodeNames(ds)
	if obs.Kube != nil {
		if un, err := obs.Kube.UnavailableNodes(ctx); err != nil {
			log.Error(err, "listing unavailable nodes")
		} else {
			c.Unavailable = un
		}
	}

	c.EtcdMembers, c.EtcdHealthyMembers = r.etcdCounts(ctx, ds, obs)

	checks := set.Spec.Rollout.HealthChecks.Checks
	switch {
	case len(checks) == 0:
		c.ChecksPassing = true
	case obs.Kube == nil:
		c.ChecksMessage = "Kubernetes API unavailable"
	default:
		results, err := obs.Kube.RunChecks(ctx, checks)
		if err != nil {
			c.ChecksMessage = fmt.Sprintf("health checks: %v", err)
			break
		}
		c.ChecksPassing = true
		var failed []string
		for _, res := range results {
			if !res.Passed {
				c.ChecksPassing = false
				failed = append(failed, fmt.Sprintf("%s: %s", res.Check, res.Message))
			}
		}
		c.ChecksMessage = strings.Join(failed, "; ")
	}

	if tc.Spec.KubeconfigSecretRef == nil {
		c.ControllerNode = r.ControllerNodeName
	}

	holds, err := r.leases.holds(ctx, tc.Name, holderIdentity(set))
	if err != nil {
		log.Error(err, "checking disruption lease")
	}
	c.HoldsLease = holds
	return c
}

// etcdCounts lists members from the first reachable control plane. A member
// that is not a node of this set counts as unhealthy, since nothing observed it.
func (r *MachineConfigSetReconciler) etcdCounts(ctx context.Context, ds *desiredState, obs *observation) (int, int) {
	for _, n := range ds.Nodes {
		o, ok := obs.Nodes[n.Node.Name]
		if !ok || !o.EtcdMember || !o.TalosReachable {
			continue
		}
		members, err := obs.Talos.EtcdMembers(ctx, obs.Addresses[n.Node.Name])
		if err != nil {
			continue
		}
		total, healthy := 0, 0
		for _, m := range members {
			if m.Learner {
				continue
			}
			total++
			if mo, ok := obs.Nodes[m.Hostname]; ok && mo.TalosReachable && mo.EtcdHealthy {
				healthy++
			}
		}
		return total, healthy
	}
	return 0, 0
}

func allNodeNames(ds *desiredState) []string {
	out := make([]string, 0, len(ds.Nodes))
	for _, n := range ds.Nodes {
		out = append(out, n.Node.Name)
	}
	return out
}

// pruneDrains forgets drain results of nodes that are not draining, so a
// result from an earlier rollout never reaches Decide.
func (r *MachineConfigSetReconciler) pruneDrains(setKey types.NamespacedName, nodes []v1alpha1.NodeStatus) {
	draining := map[string]bool{}
	for _, n := range nodes {
		if n.Phase == v1alpha1.NodeDraining {
			draining[n.Name] = true
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for k := range r.drains {
		if k.set == setKey && !draining[k.node] {
			delete(r.drains, k)
		}
	}
}
