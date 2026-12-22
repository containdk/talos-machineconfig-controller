package controller

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"sync"
	"testing/fstest"
	"time"

	"google.golang.org/grpc/codes"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
	"github.com/containdk/talos-machineconfig-controller/internal/diff"
	"github.com/containdk/talos-machineconfig-controller/internal/kubernetes"
	"github.com/containdk/talos-machineconfig-controller/internal/rollout"
	"github.com/containdk/talos-machineconfig-controller/internal/source"
	"github.com/containdk/talos-machineconfig-controller/internal/talos"
	"github.com/containdk/talos-machineconfig-controller/pkg/machineconfig"
)

// nodeFS is an artifact file system that carries its nodes, so fakeLoadDir needs no parsing.
type nodeFS struct {
	fstest.MapFS
	nodes []machineconfig.NodeConfig
}

func fakeLoadDir(fsys fs.FS, _ string) ([]machineconfig.NodeConfig, error) {
	nf, ok := fsys.(nodeFS)
	if !ok {
		return nil, errors.New("unexpected file system")
	}
	return nf.nodes, nil
}

func fakeResolve(tokenized []byte, s machineconfig.Secrets) ([]byte, error) {
	if len(s.TalosSecrets) == 0 || len(s.BootstrapSecrets) == 0 {
		return nil, machineconfig.ErrUnresolvedToken
	}
	return append([]byte("resolved:"), tokenized...), nil
}

func fakeDigest(cfg []byte) (string, error) {
	sum := sha256.Sum256(cfg)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// fakeCompare reports one change when the configurations differ, a Reboot
// change if the desired one contains "reboot".
func fakeCompare(desired, actual []byte) (diff.Result, error) {
	if bytes.Equal(desired, actual) {
		return diff.Result{}, nil
	}
	if bytes.Contains(desired, []byte("reboot")) {
		return diff.Result{Changes: []diff.Change{{Path: "machine.install.disk", Class: diff.Reboot}}}, nil
	}
	return diff.Result{Changes: []diff.Change{{Path: "machine.network", Class: diff.Live}}}, nil
}

type fakeFetcher struct {
	mu       sync.Mutex
	artifact *source.Artifact
	err      error
	calls    int
}

func (f *fakeFetcher) Fetch(_ context.Context, _ v1alpha1.SourceReference, _, _ string) (*source.Artifact, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	return f.artifact, nil
}

func (f *fakeFetcher) set(revision string, nodes []machineconfig.NodeConfig) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.artifact = &source.Artifact{Revision: revision, FS: nodeFS{MapFS: fstest.MapFS{}, nodes: nodes}}
}

func (f *fakeFetcher) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

type fakeSnapshots struct {
	mu      sync.Mutex
	m       map[string]source.Snapshot
	saves   int
	deletes []string
}

func newFakeSnapshots() *fakeSnapshots { return &fakeSnapshots{m: map[string]source.Snapshot{}} }

func (s *fakeSnapshots) Save(_ context.Context, owner *v1alpha1.MachineConfigSet, digest string, snap source.Snapshot) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	name, err := source.SnapshotName(owner.Name, digest)
	if err != nil {
		return "", err
	}
	s.saves++
	s.m[owner.Namespace+"/"+name] = snap
	return name, nil
}

func (s *fakeSnapshots) Load(_ context.Context, namespace, name string) (*source.Snapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	snap, ok := s.m[namespace+"/"+name]
	if !ok {
		return nil, source.ErrSnapshotNotFound
	}
	return &snap, nil
}

func (s *fakeSnapshots) Delete(_ context.Context, namespace, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, namespace+"/"+name)
	s.deletes = append(s.deletes, name)
	return nil
}

// fakeTalosNode is one node as the fake Talos API serves it, by address. It
// keeps the two MachineConfig slots Talos keeps: active is what runs,
// persisted is what the next boot loads. A try sets active only, a staged
// apply persisted only, a no-reboot apply both, and a reboot activates
// persisted. A nil persisted slot is a node in maintenance mode.
type fakeTalosNode struct {
	// kubernetes makes the node list a kubelet service.
	kubernetes          bool
	unhealthyContainers []string
	active              []byte
	persisted           []byte
	bootID              string
	unreachable         bool
	// maintenance is a node in Talos maintenance mode: every authenticated
	// call fails as the TLS handshake with the cluster's credentials does.
	maintenance bool
	etcdHealthy bool
	// version is the Talos version the node reports; empty is unknown.
	version string
	// forfeits counts the EtcdForfeitLeadership calls the node answered.
	forfeits int
	// images are the images pulled on the node.
	images []string
	// installed is the version an Upgrade wrote to the inactive slot; the next
	// reboot boots it.
	installed string
	// upgradeErr fails the node's next Upgrade.
	upgradeErr error
	// meta is the node's META partition. Nothing in a test's Kubernetes
	// state, status included, resets it, as an etcd restore does not.
	meta map[uint8]string
	// upgradeBusy refuses that many Upgrade calls as Talos does while an
	// install runs.
	upgradeBusy int
}

// fakeVersion returns the version named by a "talos=vX.Y.Z" word in the
// resolved configuration, or "" when it names none. "badversion" fails.
func fakeVersion(resolved []byte) (string, error) {
	if bytes.Contains(resolved, []byte("badversion")) {
		return "", errors.New("the machine configuration does not load")
	}
	for _, word := range bytes.Fields(resolved) {
		if v, ok := bytes.CutPrefix(word, []byte("talos=")); ok {
			return string(v), nil
		}
	}
	return "", nil
}

// fakeInstallerImage returns the image named by an "installer=<image>" word,
// or "" when there is none.
func fakeInstallerImage(resolved []byte) (string, error) {
	for _, word := range bytes.Fields(resolved) {
		if v, ok := bytes.CutPrefix(word, []byte("installer=")); ok {
			return string(v), nil
		}
	}
	return "", nil
}

// fakeKubernetesVersions reads kubelet=<version> and apiserver=<version> words.
func fakeKubernetesVersions(resolved []byte) (machineconfig.KubernetesVersions, error) {
	if bytes.Contains(resolved, []byte("badkubernetes")) {
		return machineconfig.KubernetesVersions{}, errors.New("the machine configuration does not load")
	}
	var kv machineconfig.KubernetesVersions
	for _, word := range bytes.Fields(resolved) {
		if v, ok := bytes.CutPrefix(word, []byte("kubelet=")); ok {
			kv.Kubelet = string(v)
		}
		if v, ok := bytes.CutPrefix(word, []byte("apiserver=")); ok {
			kv.APIServer = string(v)
		}
	}
	return kv, nil
}

// syncedNode is a reachable node running cfg in both slots.
func (n *fakeTalosNode) health() talos.NodeHealth {
	return talos.NodeHealth{Stage: "running", Ready: true, Kubernetes: n.kubernetes, UnhealthyContainers: n.unhealthyContainers}
}

func syncedNode(cfg, bootID string) *fakeTalosNode {
	n := &fakeTalosNode{bootID: bootID}
	n.set([]byte(cfg))
	return n
}

// set puts cfg in both slots.
func (n *fakeTalosNode) set(cfg []byte) {
	n.active, n.persisted = bytes.Clone(cfg), bytes.Clone(cfg)
}

// Fake operations, as the call log and opErr name them.
const (
	opDryRun  = "DryRun"
	opTry     = "ApplyTry"
	opReboot  = "Reboot"
	opForfeit = "EtcdForfeitLeadership"
	opPull    = "PullImage"
	opUpgrade = "Upgrade"
)

type fakeTalos struct {
	mu      sync.Mutex
	nodes   map[string]*fakeTalosNode
	members []talos.EtcdMember
	// calls logs every write: "DryRun <addr>", "ApplyTry <addr>",
	// "Apply <addr> NoReboot", "Apply <addr> Staged", "Reboot <addr>" and
	// "EtcdForfeitLeadership <addr>".
	calls []string
	// applyDeadline is the context deadline of the last Apply that was not a
	// dry run, nil when its context had none.
	applyDeadline *time.Time
	// applyErr fails every Apply and ApplyTry. opErr fails one operation,
	// keyed by opDryRun, opTry or the talos.ApplyMode as a string.
	applyErr error
	opErr    map[string]error
	onApply  func()
	// onReboot sees the node as the reboot finds it, before it activates the persisted slot.
	onReboot func(n *fakeTalosNode)
	news     int
	// maintenanceProbes counts MaintenanceMode calls.
	maintenanceProbes int
	metaWrites        int
	closed            int
	// newErr fails New, as when the cluster's talosconfig cannot be used.
	newErr error
	// gates block PullImage or Upgrade, keyed by opPull or opUpgrade, until
	// the channel is closed or the call's context is done, as a long pull or
	// install does. The call reports progress while it waits.
	gates map[string]chan struct{}
	// waiting counts the calls blocked at a gate right now; cancelled
	// counts those whose context ended there.
	waiting   map[string]int
	cancelled map[string]int
}

func newFakeTalos() *fakeTalos {
	return &fakeTalos{nodes: map[string]*fakeTalosNode{}, opErr: map[string]error{},
		gates: map[string]chan struct{}{}, waiting: map[string]int{}, cancelled: map[string]int{}}
}

func (f *fakeTalos) New(context.Context, []byte, string) (talos.Client, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.newErr != nil {
		return nil, f.newErr
	}
	f.news++
	return &fakeTalosClient{f: f}, nil
}

func (f *fakeTalos) record(call string) {
	f.calls = append(f.calls, call)
}

func (f *fakeTalos) callLog() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

// failOp makes one operation fail until clearOp.
func (f *fakeTalos) failOp(op string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.opErr[op] = err
}

func (f *fakeTalos) clearOp(op string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.opErr, op)
}

// block makes op wait until the returned function is called.
func (f *fakeTalos) block(op string) (release func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	gate := make(chan struct{})
	f.gates[op] = gate
	return func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.gates[op] == gate {
			delete(f.gates, op)
		}
		close(gate)
	}
}

// waitingAt is the number of op calls blocked at its gate.
func (f *fakeTalos) waitingAt(op string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.waiting[op]
}

func (f *fakeTalos) cancelledAt(op string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cancelled[op]
}

// pass waits at op's gate, if there is one, reporting progress meanwhile.
func (f *fakeTalos) pass(ctx context.Context, op string) error {
	f.mu.Lock()
	gate := f.gates[op]
	if gate != nil {
		f.waiting[op]++
	}
	f.mu.Unlock()
	if gate == nil {
		return nil
	}
	talos.ReportProgress(ctx, op+" running")
	defer func() {
		f.mu.Lock()
		f.waiting[op]--
		f.mu.Unlock()
	}()
	select {
	case <-gate:
		return nil
	case <-ctx.Done():
		f.mu.Lock()
		f.cancelled[op]++
		f.mu.Unlock()
		return ctx.Err()
	}
}

// revert restores the active slot to the persisted one, as the node does when
// a try times out.
func (f *fakeTalos) revert(addr string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if n, ok := f.nodes[addr]; ok {
		n.active = bytes.Clone(n.persisted)
	}
}

// node returns a copy of the node's state, for assertions.
func (f *fakeTalos) node(addr string) fakeTalosNode {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := f.nodes[addr]
	return fakeTalosNode{
		active: bytes.Clone(n.active), persisted: bytes.Clone(n.persisted), bootID: n.bootID,
		unreachable: n.unreachable, etcdHealthy: n.etcdHealthy, version: n.version, forfeits: n.forfeits, installed: n.installed,
	}
}

// lastApplyDeadline is the context deadline of the last non-dry-run Apply.
func (f *fakeTalos) lastApplyDeadline() *time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.applyDeadline
}

type fakeTalosClient struct{ f *fakeTalos }

func (c *fakeTalosClient) node(addr string) (*fakeTalosNode, error) {
	n, ok := c.f.nodes[addr]
	if !ok || n.unreachable {
		return nil, fmt.Errorf("%s: %w", addr, talos.ErrUnreachable)
	}
	if n.maintenance {
		return nil, &talos.APIError{Node: addr, Op: "call", Code: codes.Unavailable,
			Message: "connection error: desc = transport: authentication handshake failed"}
	}
	return n, nil
}

func (c *fakeTalosClient) MachineConfig(_ context.Context, addr string) ([]byte, error) {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	n, err := c.node(addr)
	if err != nil {
		return nil, err
	}
	return bytes.Clone(n.active), nil
}

func (c *fakeTalosClient) PersistedConfig(_ context.Context, addr string) ([]byte, error) {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	n, err := c.node(addr)
	if err != nil {
		return nil, err
	}
	if n.persisted == nil {
		return nil, fmt.Errorf("node %s: %w", addr, talos.ErrNotPersisted)
	}
	return bytes.Clone(n.persisted), nil
}

// write runs the hook, logs the call, and returns the node or the injected error.
func (c *fakeTalosClient) write(addr, op, call string) (*fakeTalosNode, error) {
	c.f.mu.Lock()
	hook := c.f.onApply
	c.f.mu.Unlock()
	if hook != nil {
		hook()
	}
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	c.f.record(call)
	if c.f.applyErr != nil {
		return nil, c.f.applyErr
	}
	if err := c.f.opErr[op]; err != nil {
		return nil, err
	}
	return c.node(addr)
}

func (c *fakeTalosClient) Apply(ctx context.Context, addr string, cfg []byte, mode talos.ApplyMode, dryRun bool) (talos.ApplyResult, error) {
	op, call := string(mode), fmt.Sprintf("Apply %s %s", addr, mode)
	if dryRun {
		op, call = opDryRun, opDryRun+" "+addr
	} else {
		c.f.mu.Lock()
		c.f.applyDeadline = nil
		if d, ok := ctx.Deadline(); ok {
			c.f.applyDeadline = &d
		}
		c.f.mu.Unlock()
	}
	n, err := c.write(addr, op, call)
	if err != nil {
		return talos.ApplyResult{}, err
	}
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	switch {
	case dryRun:
		return talos.ApplyResult{Mode: string(mode), ModeDetails: "dry run\n--- diff that must not be logged"}, nil
	case mode == talos.ApplyNoReboot:
		n.set(cfg)
	case mode == talos.ApplyStaged:
		n.persisted = bytes.Clone(cfg)
	}
	return talos.ApplyResult{Mode: string(mode)}, nil
}

func (c *fakeTalosClient) ApplyTry(_ context.Context, addr string, cfg []byte, timeout time.Duration) (talos.ApplyResult, error) {
	if timeout <= 0 {
		return talos.ApplyResult{}, fmt.Errorf("try timeout must be positive, got %s", timeout)
	}
	n, err := c.write(addr, opTry, opTry+" "+addr)
	if err != nil {
		return talos.ApplyResult{}, err
	}
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	n.active = bytes.Clone(cfg)
	return talos.ApplyResult{Mode: "Try"}, nil
}

// Reboot activates the persisted slot and changes the boot ID at once.
func (c *fakeTalosClient) Reboot(_ context.Context, addr string) error {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	c.f.record(opReboot + " " + addr)
	if err := c.f.opErr[opReboot]; err != nil {
		return err
	}
	n, err := c.node(addr)
	if err != nil {
		return err
	}
	if c.f.onReboot != nil {
		c.f.onReboot(n)
	}
	n.active = bytes.Clone(n.persisted)
	n.bootID += "-rebooted"
	if n.installed != "" {
		n.version, n.installed = n.installed, ""
	}
	return nil
}

func (c *fakeTalosClient) PullImage(ctx context.Context, addr, image string) error {
	if err := c.f.pass(ctx, opPull); err != nil {
		return err
	}
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	c.f.record(opPull + " " + addr + " " + image)
	if err := c.f.opErr[opPull]; err != nil {
		return err
	}
	n, err := c.node(addr)
	if err != nil {
		return err
	}
	if !slices.Contains(n.images, image) {
		n.images = append(n.images, image)
	}
	return nil
}

func (c *fakeTalosClient) Upgrade(ctx context.Context, addr, image string) error {
	if err := c.f.pass(ctx, opUpgrade); err != nil {
		return err
	}
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	c.f.record(opUpgrade + " " + addr + " " + image)
	n, err := c.node(addr)
	if err != nil {
		return err
	}
	if n.upgradeBusy > 0 {
		n.upgradeBusy--
		return &talos.APIError{Node: addr, Op: "upgrade", Code: codes.FailedPrecondition, Message: "another installation/upgrade is already in progress"}
	}
	if n.upgradeErr != nil {
		return n.upgradeErr
	}
	if !slices.Contains(n.images, image) {
		return errors.New("installer image not pulled")
	}
	// A digest reference carries no version; the image content does. The
	// fake knows the one installer the tests use.
	if image == testInstallerPinned {
		n.installed = "v1.14.7"
		return nil
	}
	_, tag, _ := strings.Cut(image, ":")
	n.installed = tag
	return nil
}

func (c *fakeTalosClient) BootID(_ context.Context, addr string) (string, error) {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	n, err := c.node(addr)
	if err != nil {
		return "", err
	}
	return n.bootID, nil
}

func (c *fakeTalosClient) Health(_ context.Context, addr string) (talos.NodeHealth, error) {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	if _, err := c.node(addr); err != nil {
		return talos.NodeHealth{}, err
	}
	return c.f.nodes[addr].health(), nil
}

func (c *fakeTalosClient) EtcdMembers(_ context.Context, addr string) ([]talos.EtcdMember, error) {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	if _, err := c.node(addr); err != nil {
		return nil, err
	}
	return c.f.members, nil
}

func (c *fakeTalosClient) EtcdHealthy(_ context.Context, addr string) (bool, error) {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	n, err := c.node(addr)
	if err != nil {
		return false, err
	}
	return n.etcdHealthy, nil
}

// EtcdForfeitLeadership logs the call and counts it on the node.
func (c *fakeTalosClient) EtcdForfeitLeadership(_ context.Context, addr string) error {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	c.f.record(opForfeit + " " + addr)
	if err := c.f.opErr[opForfeit]; err != nil {
		return err
	}
	n, err := c.node(addr)
	if err != nil {
		return err
	}
	n.forfeits++
	return nil
}

func (c *fakeTalosClient) Version(_ context.Context, addr string) (string, error) {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	n, err := c.node(addr)
	if err != nil {
		return "", err
	}
	return n.version, nil
}

func (c *fakeTalosClient) MaintenanceMode(_ context.Context, addr string) (bool, error) {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	n, ok := c.f.nodes[addr]
	if !ok || n.unreachable {
		return false, fmt.Errorf("%s: %w", addr, talos.ErrUnreachable)
	}
	c.f.maintenanceProbes++
	return n.maintenance, nil
}

// opWriteMeta is the operation a WriteMeta failure is injected for. META
// writes are kept out of the call log, which tests read as the list of
// configuration writes and reboots.
const opWriteMeta = "WriteMeta"

func (c *fakeTalosClient) MetaValue(_ context.Context, addr string, key uint8) (string, bool, error) {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	n, err := c.node(addr)
	if err != nil {
		return "", false, err
	}
	v, ok := n.meta[key]
	return v, ok, nil
}

func (c *fakeTalosClient) WriteMeta(_ context.Context, addr string, key uint8, value []byte) error {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	if err := c.f.opErr[opWriteMeta]; err != nil {
		return err
	}
	n, err := c.node(addr)
	if err != nil {
		return err
	}
	if n.meta == nil {
		n.meta = map[uint8]string{}
	}
	n.meta[key] = string(value)
	c.f.metaWrites++
	return nil
}

// metaValue returns the node's META value of key.
func (f *fakeTalos) metaValue(addr string, key uint8) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.nodes[addr].meta[key]
}

func (c *fakeTalosClient) Close() error {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	c.f.closed++
	return nil
}

type fakeKube struct {
	mu          sync.Mutex
	nodes       map[string]kubernetes.NodeState
	cordoned    map[string]bool
	drain       kubernetes.DrainResult
	unavailable []string
	// apiServerDown names control planes whose kube-apiserver pod is not ready.
	apiServerDown map[string]bool
	// apiServerVersion is the version every kube-apiserver pod reports.
	apiServerVersion string
	calls            []string
	newErr           error
	// down fails every request, as an API server that does not answer.
	down error
}

func newFakeKube() *fakeKube {
	return &fakeKube{nodes: map[string]kubernetes.NodeState{}, cordoned: map[string]bool{}, apiServerDown: map[string]bool{}}
}

func (k *fakeKube) New(context.Context, []byte) (kubernetes.Cluster, error) {
	if k.newErr != nil {
		return nil, k.newErr
	}
	return k, nil
}

// setDown takes the fake API server down with err, or brings it back with nil.
func (k *fakeKube) setDown(err error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.down = err
}

func (k *fakeKube) callLog() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return append([]string(nil), k.calls...)
}

func (k *fakeKube) Node(_ context.Context, name string) (kubernetes.NodeState, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.down != nil {
		return kubernetes.NodeState{}, k.down
	}
	st, ok := k.nodes[name]
	if !ok {
		return kubernetes.NodeState{Exists: true, Ready: true, Unschedulable: k.cordoned[name]}, nil
	}
	return st, nil
}

func (k *fakeKube) UnavailableNodes(context.Context) ([]string, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.down != nil {
		return nil, k.down
	}
	return k.unavailable, nil
}

func (k *fakeKube) APIServer(_ context.Context, name string) (kubernetes.APIServerState, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.down != nil {
		return kubernetes.APIServerState{}, k.down
	}
	return kubernetes.APIServerState{Ready: !k.apiServerDown[name], Version: k.apiServerVersion}, nil
}

func (k *fakeKube) Cordon(_ context.Context, name string) (bool, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.calls = append(k.calls, "Cordon "+name)
	already := k.cordoned[name]
	k.cordoned[name] = true
	return already, nil
}

func (k *fakeKube) Uncordon(_ context.Context, name string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.calls = append(k.calls, "Uncordon "+name)
	k.cordoned[name] = false
	return nil
}

func (k *fakeKube) DrainStep(_ context.Context, name string) (kubernetes.DrainResult, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.down != nil {
		return kubernetes.DrainResult{}, k.down
	}
	k.calls = append(k.calls, "DrainStep "+name)
	return k.drain, nil
}

func (k *fakeKube) RunChecks(_ context.Context, checks []v1alpha1.HealthCheck) ([]kubernetes.CheckResult, error) {
	out := make([]kubernetes.CheckResult, 0, len(checks))
	for _, c := range checks {
		out = append(out, kubernetes.CheckResult{Check: c.Kind + "/" + c.Name, Passed: true})
	}
	return out, nil
}

// scriptedDecide records every Input and answers with a function of it.
type scriptedDecide struct {
	mu     sync.Mutex
	inputs []rollout.Input
	answer func(in rollout.Input) rollout.Decision
}

func (d *scriptedDecide) Decide(in rollout.Input) rollout.Decision {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.inputs = append(d.inputs, in)
	if d.answer == nil {
		return rollout.Decision{Status: in.Status}
	}
	return d.answer(in)
}

func (d *scriptedDecide) calls() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.inputs)
}

func (d *scriptedDecide) last() rollout.Input {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.inputs[len(d.inputs)-1]
}
