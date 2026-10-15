// Package fake is an in-memory talos.Factory and talos.Client for tests.
package fake

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/containdk/talos-machineconfig-controller/internal/talos"
)

// Method names a talos.Client or talos.Factory method, for error injection and the operation log.
type Method string

// Methods of talos.Client and talos.Factory.
const (
	MethodNew           Method = "New"
	MethodMachineConfig Method = "MachineConfig"
	MethodApply         Method = "Apply"
	MethodReboot        Method = "Reboot"
	MethodBootID        Method = "BootID"
	MethodHealth        Method = "Health"
	MethodEtcdMembers   Method = "EtcdMembers"
	MethodEtcdHealthy   Method = "EtcdHealthy"
	MethodClose         Method = "Close"
)

// Node is the state of one fake node. The zero value is a reachable node.
type Node struct {
	Active []byte
	Staged []byte
	BootID string
	Health talos.NodeHealth

	// EtcdMember marks a control-plane node. Hostname and MemberID describe its member.
	EtcdMember  bool
	EtcdHealthy bool
	Learner     bool
	Hostname    string
	MemberID    uint64

	Unreachable bool
	// Rebooting is set by Reboot and cleared by CompleteReboot.
	Rebooting bool

	// DryRunResult is returned by a dry-run Apply.
	DryRunResult talos.ApplyResult
}

// HealthyNode returns a reachable, running, ready node with cfg active.
func HealthyNode(cfg []byte) Node {
	return Node{
		Active: bytes.Clone(cfg),
		Health: talos.NodeHealth{Stage: "running", Ready: true},
	}
}

// Op is one recorded call. Only calls that reached a known, reachable node or
// were rejected by an injected error are recorded, plus New and Close.
type Op struct {
	Method Method
	Node   string
	Mode   talos.ApplyMode
	DryRun bool
	Config []byte
	Err    error
}

// Fake is a talos.Factory. Every Client it returns shares its nodes.
type Fake struct {
	mu sync.Mutex

	autoRecover bool

	nodes   map[string]*Node
	errs    map[errKey]error
	ops     []Op
	boots   int
	open    int
	configs []NewCall
}

// NewCall records the arguments of a Factory.New call.
type NewCall struct {
	Talosconfig []byte
	ContextName string
}

type errKey struct {
	method Method
	node   string
}

var _ talos.Factory = (*Fake)(nil)

// New returns an empty Fake.
func New() *Fake {
	return &Fake{
		nodes: map[string]*Node{},
		errs:  map[errKey]error{},
	}
}

// AddNode adds or replaces a node. A node without a boot ID gets one.
func (f *Fake) AddNode(addr string, n Node) {
	f.mu.Lock()
	defer f.mu.Unlock()

	n = cloneNode(n)
	if n.BootID == "" {
		n.BootID = f.nextBootID(addr)
	}

	f.nodes[addr] = &n
}

// SetAutoRecover makes Reboot complete at once, as if CompleteReboot were called.
func (f *Fake) SetAutoRecover(on bool) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.autoRecover = on
}

// RemoveNode deletes a node; calls to it then fail as unreachable.
func (f *Fake) RemoveNode(addr string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	delete(f.nodes, addr)
}

// Node returns a copy of a node's state.
func (f *Fake) Node(addr string) (Node, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()

	n, ok := f.nodes[addr]
	if !ok {
		return Node{}, false
	}

	return cloneNode(*n), true
}

// UpdateNode changes a node in place under the lock. It reports whether the node exists.
func (f *Fake) UpdateNode(addr string, fn func(*Node)) bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	n, ok := f.nodes[addr]
	if ok {
		fn(n)
	}

	return ok
}

// SetReachable makes a node answer or stop answering.
func (f *Fake) SetReachable(addr string, reachable bool) {
	f.UpdateNode(addr, func(n *Node) { n.Unreachable = !reachable })
}

// SetError makes method fail with err on node, or on every node when node is
// empty. A node-specific error wins. A nil err clears the injection.
// For MethodNew the node is ignored.
func (f *Fake) SetError(method Method, node string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if method == MethodNew {
		node = ""
	}

	k := errKey{method: method, node: node}
	if err == nil {
		delete(f.errs, k)

		return
	}

	f.errs[k] = err
}

// CompleteReboot brings a rebooting node back: staged configuration becomes
// active, the boot ID changes and the node is reachable again.
func (f *Fake) CompleteReboot(addr string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	n, ok := f.nodes[addr]
	if !ok {
		return fmt.Errorf("fake: unknown node %s", addr)
	}

	if !n.Rebooting {
		return fmt.Errorf("fake: node %s is not rebooting", addr)
	}

	f.completeReboot(addr, n)

	return nil
}

// Ops returns a copy of the operation log.
func (f *Fake) Ops() []Op {
	f.mu.Lock()
	defer f.mu.Unlock()

	out := make([]Op, len(f.ops))
	for i, op := range f.ops {
		op.Config = bytes.Clone(op.Config)
		out[i] = op
	}

	return out
}

// OpsFor returns the logged calls of one method, on any node.
func (f *Fake) OpsFor(method Method) []Op {
	var out []Op

	for _, op := range f.Ops() {
		if op.Method == method {
			out = append(out, op)
		}
	}

	return out
}

// ResetOps clears the operation log.
func (f *Fake) ResetOps() {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.ops = nil
}

// OpenClients is the number of clients created and not yet closed.
func (f *Fake) OpenClients() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.open
}

// NewCalls returns the arguments of every Factory.New call.
func (f *Fake) NewCalls() []NewCall {
	f.mu.Lock()
	defer f.mu.Unlock()

	out := make([]NewCall, len(f.configs))
	for i, c := range f.configs {
		out[i] = NewCall{Talosconfig: bytes.Clone(c.Talosconfig), ContextName: c.ContextName}
	}

	return out
}

// New implements talos.Factory.
func (f *Fake) New(_ context.Context, talosconfig []byte, contextName string) (talos.Client, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.configs = append(f.configs, NewCall{Talosconfig: bytes.Clone(talosconfig), ContextName: contextName})

	if err := f.errs[errKey{method: MethodNew}]; err != nil {
		f.ops = append(f.ops, Op{Method: MethodNew, Err: err})

		return nil, err
	}

	f.ops = append(f.ops, Op{Method: MethodNew})
	f.open++

	return &client{f: f}, nil
}

func (f *Fake) nextBootID(addr string) string {
	f.boots++

	return fmt.Sprintf("%s/boot-%d", addr, f.boots)
}

func (f *Fake) completeReboot(addr string, n *Node) {
	if n.Staged != nil {
		n.Active = n.Staged
		n.Staged = nil
	}

	n.BootID = f.nextBootID(addr)
	n.Rebooting = false
	n.Unreachable = false
}

// begin checks injected errors and reachability, and logs the call. It must be called with f.mu held.
func (f *Fake) begin(ctx context.Context, op Op) (*Node, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	err := f.errs[errKey{method: op.Method, node: op.Node}]
	if err == nil {
		err = f.errs[errKey{method: op.Method}]
	}

	n, ok := f.nodes[op.Node]
	if err == nil && (!ok || n.Unreachable) {
		return nil, fmt.Errorf("node %s: %w", op.Node, talos.ErrUnreachable)
	}

	op.Config = bytes.Clone(op.Config)
	op.Err = err
	f.ops = append(f.ops, op)

	if err != nil {
		return nil, err
	}

	return n, nil
}

type client struct {
	f      *Fake
	closed bool
}

var _ talos.Client = (*client)(nil)

var errClosed = errors.New("fake: client is closed")

func (c *client) lockedBegin(ctx context.Context, op Op) (*Node, error) {
	if c.closed {
		return nil, errClosed
	}

	return c.f.begin(ctx, op)
}

func (c *client) MachineConfig(ctx context.Context, node string) ([]byte, error) {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()

	n, err := c.lockedBegin(ctx, Op{Method: MethodMachineConfig, Node: node})
	if err != nil {
		return nil, err
	}

	return bytes.Clone(n.Active), nil
}

func (c *client) Apply(ctx context.Context, node string, cfg []byte, mode talos.ApplyMode, dryRun bool) (talos.ApplyResult, error) {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()

	if mode != talos.ApplyNoReboot && mode != talos.ApplyStaged {
		return talos.ApplyResult{}, fmt.Errorf("unsupported apply mode %q", mode)
	}

	n, err := c.lockedBegin(ctx, Op{Method: MethodApply, Node: node, Mode: mode, DryRun: dryRun, Config: cfg})
	if err != nil {
		return talos.ApplyResult{}, err
	}

	if dryRun {
		res := n.DryRunResult
		res.Warnings = slices.Clone(res.Warnings)

		if res.Mode == "" {
			res.Mode = string(mode)
		}

		return res, nil
	}

	switch mode {
	case talos.ApplyNoReboot:
		n.Active = bytes.Clone(cfg)
		n.Staged = nil
	case talos.ApplyStaged:
		n.Staged = bytes.Clone(cfg)
	}

	return talos.ApplyResult{Mode: string(mode)}, nil
}

func (c *client) Reboot(ctx context.Context, node string) error {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()

	n, err := c.lockedBegin(ctx, Op{Method: MethodReboot, Node: node})
	if err != nil {
		return err
	}

	n.Rebooting = true
	n.Unreachable = true

	if c.f.autoRecover {
		c.f.completeReboot(node, n)
	}

	return nil
}

func (c *client) BootID(ctx context.Context, node string) (string, error) {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()

	n, err := c.lockedBegin(ctx, Op{Method: MethodBootID, Node: node})
	if err != nil {
		return "", err
	}

	return n.BootID, nil
}

func (c *client) Health(ctx context.Context, node string) (talos.NodeHealth, error) {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()

	n, err := c.lockedBegin(ctx, Op{Method: MethodHealth, Node: node})
	if err != nil {
		return talos.NodeHealth{}, err
	}

	h := n.Health
	h.UnhealthyServices = slices.Clone(h.UnhealthyServices)

	return h, nil
}

// EtcdMembers lists every node marked as an etcd member, reachable or not, sorted by member ID.
func (c *client) EtcdMembers(ctx context.Context, node string) ([]talos.EtcdMember, error) {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()

	n, err := c.lockedBegin(ctx, Op{Method: MethodEtcdMembers, Node: node})
	if err != nil {
		return nil, err
	}

	if !n.EtcdMember {
		return nil, fmt.Errorf("node %s: etcd is not running on a worker", node)
	}

	var members []talos.EtcdMember

	for _, m := range c.f.nodes {
		if m.EtcdMember {
			members = append(members, talos.EtcdMember{ID: m.MemberID, Hostname: m.Hostname, Learner: m.Learner})
		}
	}

	slices.SortFunc(members, func(a, b talos.EtcdMember) int {
		switch {
		case a.ID < b.ID:
			return -1
		case a.ID > b.ID:
			return 1
		default:
			return 0
		}
	})

	return members, nil
}

func (c *client) EtcdHealthy(ctx context.Context, node string) (bool, error) {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()

	n, err := c.lockedBegin(ctx, Op{Method: MethodEtcdHealthy, Node: node})
	if err != nil {
		return false, err
	}

	if !n.EtcdMember {
		return false, fmt.Errorf("node %s: etcd is not running on a worker", node)
	}

	return n.EtcdHealthy, nil
}

func (c *client) Close() error {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()

	if c.closed {
		return nil
	}

	c.closed = true
	c.f.open--
	c.f.ops = append(c.f.ops, Op{Method: MethodClose})

	if err := c.f.errs[errKey{method: MethodClose}]; err != nil {
		return err
	}

	return nil
}

func cloneNode(n Node) Node {
	n.Active = bytes.Clone(n.Active)
	n.Staged = bytes.Clone(n.Staged)
	n.Health.UnhealthyServices = slices.Clone(n.Health.UnhealthyServices)
	n.DryRunResult.Warnings = slices.Clone(n.DryRunResult.Warnings)

	return n
}
