package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
	"github.com/containdk/talos-machineconfig-controller/internal/diff"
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
	// Step is the Kubernetes upgrade step the nodes were observed in, and
	// Targets the intermediate configuration of that step per node. While
	// Step moves components, actions send a node its target and never the
	// desired configuration.
	Step    v1alpha1.KubernetesStep
	Targets map[string][]byte

	Talos talos.Client
	// Kube is nil when the cluster's Kubernetes API client could not be built.
	Kube kubernetes.Cluster
	// Reader lists the cluster's tuppr upgrades. It is nil when it could not
	// be built, and readerErr then says why.
	Reader    client.Reader
	readerErr error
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
		Targets:   map[string][]byte{},
	}
	if ro := set.Status.Rollout; ro != nil && ro.Phase != v1alpha1.RolloutCompleted {
		obs.Step = ro.KubernetesStep
	}
	comps := rollout.StepComponents(obs.Step)

	tcl, err := r.clients.talosClient(ctx, r.Talos, tcKey, creds, tc.Spec.Context)
	if err != nil {
		return nil, &conditionError{Reason: ReasonTalosClientFailed, Message: fmt.Sprintf("Talos client for %s: %v", tc.Name, err), Retry: err}
	}
	tcl = r.Metrics.instrumentTalos(tcl, tc.Name)
	obs.Talos = tcl

	standalone := withoutKubernetes(tc)
	var kc kubernetes.Cluster
	if !standalone {
		if kc, err = r.clients.kubeCluster(ctx, r.Kubernetes, tcKey, creds); err != nil {
			log.Error(err, "building Kubernetes client", "cluster", tc.Name)
		}
		rd, err := r.clients.reader(ctx, r.Readers, tcKey, creds)
		if err != nil {
			log.Error(err, "building reader for upgrade holds", "cluster", tc.Name)
			obs.readerErr = err
		}
		obs.Kube, obs.Reader = kc, rd
	}

	previous := map[string]v1alpha1.NodeStatus{}
	for _, n := range set.Status.Nodes {
		previous[n.Name] = n
	}
	r.pruneDrains(setKey, set.Status.Nodes)
	// The approval records matter only while an approval names the digest
	// the nodes are compared with; reading them costs a call per node.
	approved, _ := approval(set, ds.Desired.Digest)
	readRecords := set.Spec.Mode == v1alpha1.ModeReconcile && approved.Digest == ds.Desired.Digest

	for _, n := range ds.Nodes {
		o, addr, note, target, ok := r.observeNode(ctx, tcl, kc, standalone, n.Node, previous[n.Node.Name].Address, ds.Resolved[n.Node.Name], comps)
		if target != nil {
			obs.Targets[n.Node.Name] = target
		}
		if note != "" {
			obs.Notes[n.Node.Name] = note
		}
		if addr != "" {
			obs.Addresses[n.Node.Name] = addr
		}
		if !ok {
			continue
		}
		if readRecords && o.TalosReachable {
			if note := readApprovals(ctx, tcl, addr, &o); note != "" {
				obs.Notes[n.Node.Name] = strings.TrimPrefix(obs.Notes[n.Node.Name]+"; "+note, "; ")
			}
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
// for status, the intermediate configuration of the Kubernetes step that
// moves the given components, and whether the node counts as observed. A node
// whose Talos API answered with an error is left unobserved, so Decide does
// not act on it. With components, the node is compared with the intermediate
// configuration instead of the desired one. A standalone node runs no
// Kubernetes, so neither kc nor its etcd member is asked.
func (r *MachineConfigSetReconciler) observeNode(ctx context.Context, tcl talos.Client, kc kubernetes.Cluster, standalone bool, n machineconfig.Node, previousAddr string, desired []byte, components []string) (rollout.Observation, string, string, []byte, bool) {
	var o rollout.Observation
	o.EtcdMember = !standalone && n.Role == machineconfig.RoleControlPlane
	observeKube := func() string {
		if standalone {
			return ""
		}
		return r.observeKube(ctx, kc, n.Name, &o)
	}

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
		observeKube()
		return o, "", "Talos API unreachable", nil, true
	}
	if err != nil {
		// A node in maintenance mode answers with a certificate the cluster's
		// CA did not sign, so the read fails at the handshake. Only a positive
		// answer from the node changes anything: the node is then observed and
		// reported, and Decide sends it nothing.
		if maint, perr := tcl.MaintenanceMode(ctx, addr); perr == nil && maint {
			o.Maintenance = true
			observeKube()
			return o, "", "Talos maintenance mode", nil, true
		}
		return o, addr, fmt.Sprintf("reading machine configuration: %v", err), nil, false
	}
	o.TalosReachable, o.Address = true, addr

	// Decide needs the images talosctl upgrade-k8s wrote on the node, which a
	// configuration without images would drop.
	active, err := r.KubernetesVersions(actual)
	if err != nil {
		return o, addr, fmt.Sprintf("reading Kubernetes versions of the active machine configuration: %v", err), nil, false
	}
	o.ActiveKubernetes = componentVersions(active)

	var notes []string
	// Built from the active configuration, so once a step's try is active,
	// building it again yields the same configuration.
	target := desired
	if len(components) > 0 {
		if target, err = r.Intermediate(actual, desired, components); err != nil {
			// Decide pauses the node; nothing is compared or sent.
			o.StepError = err.Error()
			notes = append(notes, "intermediate configuration: "+o.StepError)
		}
	}

	persisted, err := tcl.PersistedConfig(ctx, addr)
	if o.StepError == "" {
		res, err := r.Compare(target, actual)
		if err != nil {
			return o, addr, fmt.Sprintf("comparing machine configuration: %v", err), nil, false
		}
		o.InSync = res.InSync()
		o.NeedsReboot = res.RequiresReboot()
		o.RebootPaths = res.RebootPaths(maxRebootPaths)
		o.Changes, o.ChangeCount = configChanges(res)
	}

	// The persisted slot is what the node boots with. It differs from the
	// active one during a try and after a staged apply, and Decide reads it to
	// tell those apart, so a node whose slot cannot be read is not acted on.
	switch {
	case errors.Is(err, talos.ErrNotPersisted):
		// An installed node has none until its first no-reboot or staged
		// apply after boot; Decide settles what that means.
		o.PersistedMissing = o.StepError == ""
	case err != nil:
		return o, addr, fmt.Sprintf("reading persisted machine configuration: %v", err), nil, false
	case o.StepError == "":
		pres, err := r.Compare(target, persisted)
		if err != nil {
			return o, addr, fmt.Sprintf("comparing persisted machine configuration: %v", err), nil, false
		}
		o.PersistedInSync = pres.InSync()
	}

	if o.BootID, err = tcl.BootID(ctx, addr); err != nil {
		notes = append(notes, fmt.Sprintf("boot ID: %v", err))
	}
	// An unknown version holds nothing, so a failed read only leaves a note.
	if o.TalosVersion, err = tcl.Version(ctx, addr); err != nil {
		notes = append(notes, fmt.Sprintf("version: %v", err))
	}
	// The classifier compares two configurations and calls an installer tag
	// change an Upgrade. A node that already runs that version needs none.
	if want, err := r.Version(desired); err == nil && want != "" && want == o.TalosVersion {
		for i := range o.Changes {
			if o.Changes[i].Class == string(diff.Upgrade) {
				o.Changes[i].Class = string(diff.Ignored)
			}
		}
	}
	if h, err := tcl.Health(ctx, addr); err != nil {
		notes = append(notes, fmt.Sprintf("health: %v", err))
	} else {
		o.TalosHealthy = h.Stage == "running" && h.Ready && len(h.UnhealthyServices) == 0 && len(h.UnhealthyContainers) == 0
		o.KubernetesAbsent = !h.Kubernetes
		o.UnhealthyContainers = h.UnhealthyContainers
		if len(h.UnhealthyContainers) > 0 {
			notes = append(notes, "containers not healthy: "+strings.Join(h.UnhealthyContainers, ", "))
		}
	}
	if o.EtcdMember {
		if o.EtcdHealthy, err = tcl.EtcdHealthy(ctx, addr); err != nil {
			notes = append(notes, fmt.Sprintf("etcd: %v", err))
		}
	}
	if note := observeKube(); note != "" {
		notes = append(notes, note)
	}
	if len(components) == 0 || o.StepError != "" {
		target = nil
	}
	return o, addr, strings.Join(notes, "; "), target, true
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
	o.KubeletVersion = st.KubeletVersion
	if !o.EtcdMember {
		return ""
	}
	// Node Ready only says the kubelet runs; a control plane is verified by its
	// API server. Without the Kubernetes API it stays false.
	as, err := kc.APIServer(ctx, name)
	if err != nil {
		return fmt.Sprintf("kube-apiserver: %v", err)
	}
	o.APIServerReady, o.APIServerVersion = as.Ready, as.Version
	return ""
}

// configChanges maps the comparison's changes to status, capped at
// maxChanges. The count is the full number.
func configChanges(res diff.Result) ([]v1alpha1.ConfigChange, int) {
	count := len(res.Changes)
	if count == 0 {
		return nil, 0
	}
	out := make([]v1alpha1.ConfigChange, 0, min(count, maxChanges))
	for _, c := range res.Changes[:min(count, maxChanges)] {
		out = append(out, v1alpha1.ConfigChange{Path: c.Path, Class: string(c.Class)})
	}
	return out, count
}

func (r *MachineConfigSetReconciler) observeCluster(ctx context.Context, set *v1alpha1.MachineConfigSet, tc *v1alpha1.TalosCluster, ds *desiredState, obs *observation) rollout.ClusterObservation {
	log := ctrl.LoggerFrom(ctx)
	if withoutKubernetes(tc) {
		return r.observeStandalone(ctx, set, tc, ds, obs)
	}
	var c rollout.ClusterObservation

	// Without the Kubernetes API, assume every node is unavailable so the budget blocks disruption.
	c.Unavailable = allNodeNames(ds)
	c.KubernetesAPIDown = obs.Kube == nil
	if obs.Kube != nil {
		if un, err := obs.Kube.UnavailableNodes(ctx); err != nil {
			log.Error(err, "listing unavailable nodes")
			c.KubernetesAPIDown = notAnswering(err)
		} else {
			c.Unavailable = un
		}
	}
	c.Remote = tc.Spec.KubeconfigSecretRef != nil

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

	// Without a reader the upgrades cannot be ruled out, so the cluster holds.
	if obs.Reader == nil {
		c.Holds = []string{fmt.Sprintf("tuppr upgrades could not be listed: %v", obs.readerErr)}
	} else {
		c.Holds = upgradeHolds(ctx, obs.Reader)
	}
	return c
}

func withoutKubernetes(tc *v1alpha1.TalosCluster) bool {
	return tc.Spec.Kubernetes == v1alpha1.KubernetesNone
}

// observeStandalone is observeCluster for nodes that run no Kubernetes. The
// budget counts the nodes of this set whose Talos health is not good, since
// no API lists the others.
func (r *MachineConfigSetReconciler) observeStandalone(ctx context.Context, set *v1alpha1.MachineConfigSet, tc *v1alpha1.TalosCluster, ds *desiredState, obs *observation) rollout.ClusterObservation {
	c := rollout.ClusterObservation{NoKubernetes: true, Remote: true, ChecksPassing: true}
	if len(set.Spec.Rollout.HealthChecks.Checks) > 0 {
		c.ChecksPassing = false
		c.ChecksMessage = "spec.rollout.healthChecks.checks reads Kubernetes objects, and the TalosCluster has kubernetes None"
	}
	for _, n := range ds.Nodes {
		o := obs.Nodes[n.Node.Name]
		// A node not installed yet is out of service without being disrupted.
		st := nodeStatusOf(set, n.Node.Name)
		if o.TalosHealthy || o.Maintenance || (st != nil && st.Phase == v1alpha1.NodeAwaitingNode) {
			continue
		}
		c.Unavailable = append(c.Unavailable, n.Node.Name)
	}
	holds, err := r.leases.holds(ctx, tc.Name, holderIdentity(set))
	if err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "checking disruption lease")
	}
	c.HoldsLease = holds
	return c
}

// notAnswering reports whether a failed request means the Kubernetes API is
// down: no answer at all, or an API server that answers it cannot serve.
// A refusal such as Forbidden is an answer.
func notAnswering(err error) bool {
	var st apierrors.APIStatus
	if errors.As(err, &st) {
		return st.Status().Code >= http.StatusInternalServerError
	}
	return true
}

// etcdCounts lists members from the first reachable control plane and counts
// the voting ones. A learner does not vote, so it is left out of both counts
// and marked on its node's observation. A member that is not a node of this
// set counts as unhealthy, since nothing observed it.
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
			mo, known := obs.Nodes[m.Hostname]
			if m.Learner {
				if known {
					mo.EtcdLearner = true
					obs.Nodes[m.Hostname] = mo
				}
				continue
			}
			total++
			if known && mo.TalosReachable && mo.EtcdHealthy {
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
