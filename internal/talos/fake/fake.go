// Package fake is an in-memory talos.Factory and talos.Client for tests.
package fake

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sync"
	"time"

	"google.golang.org/grpc/codes"

	"github.com/containdk/talos-machineconfig-controller/internal/talos"
)

// Method names a talos.Client or talos.Factory method, for error injection and the operation log.
type Method string

// Methods of talos.Client and talos.Factory.
const (
	MethodNew             Method = "New"
	MethodMachineConfig   Method = "MachineConfig"
	MethodPersistedConfig Method = "PersistedConfig"
	MethodApply           Method = "Apply"
	MethodApplyTry        Method = "ApplyTry"
	MethodReboot          Method = "Reboot"
	MethodPullImage       Method = "PullImage"
	MethodUpgrade         Method = "Upgrade"
	MethodBootID          Method = "BootID"
	MethodHealth          Method = "Health"
	MethodEtcdMembers     Method = "EtcdMembers"
	MethodEtcdHealthy     Method = "EtcdHealthy"
	// MethodEtcdForfeitLeadership is recorded for every forfeit, whether or not the member led.
	MethodEtcdForfeitLeadership Method = "EtcdForfeitLeadership"
	MethodVersion               Method = "Version"
	MethodMaintenanceMode       Method = "MaintenanceMode"
	MethodMetaValue             Method = "MetaValue"
	MethodWriteMeta             Method = "WriteMeta"
	MethodClose                 Method = "Close"
)

// Node is the state of one fake node. The zero value is a reachable node.
//
// Active and Persisted are the two MachineConfig slots Talos keeps: Active
// is what runs, Persisted is what the next boot loads. A NoReboot apply
// sets both, a Staged apply sets Persisted, a try sets Active. A nil
// Persisted is a node without a persisted MachineConfig resource.
type Node struct {
	Active    []byte
	Persisted []byte
	BootID    string
	Health    talos.NodeHealth

	// TryDeadline is when an active try reverts; zero when no try is active.
	TryDeadline time.Time
	// TriedConfig is the configuration the active try activated.
	TriedConfig []byte
	// RevertConfig is what Active becomes when the try reverts: whatever
	// was active when the try was issued, as in Talos.
	RevertConfig []byte

	// EtcdMember marks a control-plane node. Hostname and MemberID describe its member.
	EtcdMember  bool
	EtcdHealthy bool
	// EtcdAlarm raises an etcd alarm for this member, which makes it unhealthy.
	EtcdAlarm bool
	Learner   bool
	Hostname  string
	MemberID  uint64
	// Forfeits counts the EtcdForfeitLeadership calls the member answered.
	Forfeits int

	// Version is the Talos version tag the node reports, such as v1.14.1.
	Version string

	Unreachable bool
	// Maintenance is a node in Talos maintenance mode. Every call but
	// MaintenanceMode fails as the TLS handshake with the cluster's
	// credentials does.
	Maintenance bool
	// Rebooting is set by Reboot and cleared by CompleteReboot.
	Rebooting bool

	// DryRunResult is returned by a dry-run Apply.
	DryRunResult talos.ApplyResult

	// Images are the images pulled on the node. Upgrade needs its installer here.
	Images []string
	// UpgradeExitCode is what the installer of the next Upgrade exits with.
	// Non-zero fails the upgrade with talos.ErrUpgradeFailed.
	UpgradeExitCode int32
	// InstalledVersion is the version an Upgrade wrote to the inactive slot,
	// taken from the installer tag. The next reboot boots it, unless
	// FallBack is set.
	InstalledVersion string
	// FallBack makes the next reboot after an upgrade boot the old version
	// again, as Talos does when the new slot fails to boot.
	FallBack bool

	// Meta holds the node's META partition by key. It survives reboots and
	// upgrades, as on a real node.
	Meta map[uint8]string
}

// HealthyNode returns a reachable, running, ready node with cfg active and persisted.
func HealthyNode(cfg []byte) Node {
	return Node{
		Active:    bytes.Clone(cfg),
		Persisted: bytes.Clone(cfg),
		Health:    talos.NodeHealth{Stage: "running", Ready: true},
	}
}

// Op is one recorded call. Only calls that reached a known, reachable node or
// were rejected by an injected error are recorded, plus New and Close.
type Op struct {
	Method Method
	Node   string
	Mode   talos.ApplyMode
	DryRun bool
	// Config is the applied configuration, or the image of a PullImage or Upgrade.
	Config []byte
	// Timeout is the try timeout of an ApplyTry.
	Timeout time.Duration
	Err     error
}

// Fake is a talos.Factory. Every Client it returns shares its nodes.
type Fake struct {
	mu sync.Mutex

	autoRecover bool
	now         func() time.Time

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
		now:   time.Now,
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

// SetClock replaces the clock ApplyTry stamps deadlines with. A nil clock restores time.Now.
func (f *Fake) SetClock(now func() time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if now == nil {
		now = time.Now
	}

	f.now = now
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

// CompleteReboot brings a rebooting node back: the persisted configuration
// becomes active, any try is dropped, the boot ID changes and the node is
// reachable again.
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

// RevertTry ends a node's try as Talos does when the timer fires: Active
// becomes the revert target. It fails when no try is active.
func (f *Fake) RevertTry(addr string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	n, ok := f.nodes[addr]
	if !ok {
		return fmt.Errorf("fake: unknown node %s", addr)
	}

	if n.TryDeadline.IsZero() {
		return fmt.Errorf("fake: node %s has no active try", addr)
	}

	revertTry(n)

	return nil
}

// ExpireTries reverts every try whose deadline is at or before now, and
// returns the addresses reverted.
func (f *Fake) ExpireTries(now time.Time) []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	var reverted []string

	for addr, n := range f.nodes {
		if !n.TryDeadline.IsZero() && !now.Before(n.TryDeadline) {
			revertTry(n)

			reverted = append(reverted, addr)
		}
	}

	slices.Sort(reverted)

	return reverted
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
	if n.InstalledVersion != "" && !n.FallBack {
		n.Version = n.InstalledVersion
	}

	n.InstalledVersion = ""
	n.Active = bytes.Clone(n.Persisted)
	clearTry(n)

	n.BootID = f.nextBootID(addr)
	n.Rebooting = false
	n.Unreachable = false
}

func revertTry(n *Node) {
	n.Active = n.RevertConfig
	clearTry(n)
}

func clearTry(n *Node) {
	n.TryDeadline = time.Time{}
	n.TriedConfig = nil
	n.RevertConfig = nil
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

	if err == nil && n.Maintenance && op.Method != MethodMaintenanceMode {
		err = &talos.APIError{Node: op.Node, Op: string(op.Method), Code: codes.Unavailable,
			Message: "connection error: desc = transport: authentication handshake failed"}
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

func (c *client) PersistedConfig(ctx context.Context, node string) ([]byte, error) {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()

	n, err := c.lockedBegin(ctx, Op{Method: MethodPersistedConfig, Node: node})
	if err != nil {
		return nil, err
	}

	if n.Persisted == nil {
		return nil, fmt.Errorf("node %s: %w", node, talos.ErrNotPersisted)
	}

	return bytes.Clone(n.Persisted), nil
}

// Apply follows the Talos server: a dry run changes nothing, and any other
// apply cancels an active try's timer before touching the slots. A Staged
// apply therefore leaves a tried configuration active, with nothing left
// to revert it until the next reboot.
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

	clearTry(n)

	switch mode {
	case talos.ApplyNoReboot:
		n.Active = bytes.Clone(cfg)
		n.Persisted = bytes.Clone(cfg)
	case talos.ApplyStaged:
		n.Persisted = bytes.Clone(cfg)
	}

	return talos.ApplyResult{Mode: string(mode)}, nil
}

// ApplyTry activates cfg until the deadline. The revert target is whatever
// is active now, so a try issued during a try reverts to the first tried
// configuration, as Talos does.
func (c *client) ApplyTry(ctx context.Context, node string, cfg []byte, timeout time.Duration) (talos.ApplyResult, error) {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()

	if timeout <= 0 {
		return talos.ApplyResult{}, fmt.Errorf("try timeout must be positive, got %s", timeout)
	}

	n, err := c.lockedBegin(ctx, Op{Method: MethodApplyTry, Node: node, Config: cfg, Timeout: timeout})
	if err != nil {
		return talos.ApplyResult{}, err
	}

	n.RevertConfig = n.Active
	n.Active = bytes.Clone(cfg)
	n.TriedConfig = bytes.Clone(cfg)
	n.TryDeadline = c.f.now().Add(timeout)

	return talos.ApplyResult{Mode: "TRY"}, nil
}

func (c *client) PullImage(ctx context.Context, node, image string) error {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()

	n, err := c.lockedBegin(ctx, Op{Method: MethodPullImage, Node: node, Config: []byte(image)})
	if err != nil {
		return err
	}

	if !slices.Contains(n.Images, image) {
		n.Images = append(n.Images, image)
	}

	return nil
}

var imageTag = regexp.MustCompile(`:(v\d+\.\d+\.\d+(?:-(?:alpha|beta|rc)\.\d+)?)`)

func (c *client) Upgrade(ctx context.Context, node, image string) error {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()

	n, err := c.lockedBegin(ctx, Op{Method: MethodUpgrade, Node: node, Config: []byte(image)})
	if err != nil {
		return err
	}

	if !slices.Contains(n.Images, image) {
		// LifecycleService.Upgrade looks the image up and does not pull it.
		return fmt.Errorf("node %s: upgrade: image %s not found", node, image)
	}

	if n.UpgradeExitCode != 0 {
		return fmt.Errorf("node %s: upgrade: exit code %d: %w", node, n.UpgradeExitCode, talos.ErrUpgradeFailed)
	}

	m := imageTag.FindStringSubmatch(image)
	if m == nil {
		return fmt.Errorf("node %s: upgrade: image %s has no version tag", node, image)
	}

	n.InstalledVersion = m[1]

	return nil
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

	return n.EtcdHealthy && !n.EtcdAlarm, nil
}

// EtcdForfeitLeadership counts the call on the member. As in Talos, a
// member that does not lead answers without error; a worker refuses.
func (c *client) EtcdForfeitLeadership(ctx context.Context, node string) error {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()

	n, err := c.lockedBegin(ctx, Op{Method: MethodEtcdForfeitLeadership, Node: node})
	if err != nil {
		return err
	}

	if !n.EtcdMember {
		return fmt.Errorf("node %s: etcd is not running on a worker", node)
	}

	n.Forfeits++

	return nil
}

func (c *client) Version(ctx context.Context, node string) (string, error) {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()

	n, err := c.lockedBegin(ctx, Op{Method: MethodVersion, Node: node})
	if err != nil {
		return "", err
	}

	return n.Version, nil
}

func (c *client) MaintenanceMode(ctx context.Context, node string) (bool, error) {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()

	n, err := c.lockedBegin(ctx, Op{Method: MethodMaintenanceMode, Node: node})
	if err != nil {
		return false, err
	}

	return n.Maintenance, nil
}

func (c *client) MetaValue(ctx context.Context, node string, key uint8) (string, bool, error) {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()

	n, err := c.lockedBegin(ctx, Op{Method: MethodMetaValue, Node: node})
	if err != nil {
		return "", false, err
	}

	v, ok := n.Meta[key]

	return v, ok, nil
}

func (c *client) WriteMeta(ctx context.Context, node string, key uint8, value []byte) error {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()

	n, err := c.lockedBegin(ctx, Op{Method: MethodWriteMeta, Node: node, Config: value})
	if err != nil {
		return err
	}

	if n.Meta == nil {
		n.Meta = map[uint8]string{}
	}

	n.Meta[key] = string(value)

	return nil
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
	n.Persisted = bytes.Clone(n.Persisted)
	n.TriedConfig = bytes.Clone(n.TriedConfig)
	n.RevertConfig = bytes.Clone(n.RevertConfig)
	n.Health.UnhealthyServices = slices.Clone(n.Health.UnhealthyServices)
	n.DryRunResult.Warnings = slices.Clone(n.DryRunResult.Warnings)
	n.Meta = maps.Clone(n.Meta)

	return n
}
