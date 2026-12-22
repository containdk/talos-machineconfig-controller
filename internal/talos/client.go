package talos

import (
	"context"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/cosi-project/runtime/pkg/safe"
	"github.com/cosi-project/runtime/pkg/state"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/siderolabs/talos/pkg/machinery/api/common"
	machineapi "github.com/siderolabs/talos/pkg/machinery/api/machine"
	talosclient "github.com/siderolabs/talos/pkg/machinery/client"
	clientconfig "github.com/siderolabs/talos/pkg/machinery/client/config"
	configres "github.com/siderolabs/talos/pkg/machinery/resources/config"
	runtimeres "github.com/siderolabs/talos/pkg/machinery/resources/runtime"
)

// DefaultCallTimeout bounds a call whose context has no deadline.
const DefaultCallTimeout = 30 * time.Second

// Option configures the real Factory.
type Option func(*options)

type options struct {
	callTimeout time.Duration
	dialOptions []grpc.DialOption
}

// WithCallTimeout sets the timeout for calls whose context has no deadline.
func WithCallTimeout(d time.Duration) Option {
	return func(o *options) { o.callTimeout = d }
}

// WithDialOptions adds gRPC dial options to every node connection.
func WithDialOptions(opts ...grpc.DialOption) Option {
	return func(o *options) { o.dialOptions = append(o.dialOptions, opts...) }
}

// NewFactory returns a Factory backed by the Talos machinery client.
func NewFactory(opts ...Option) Factory {
	o := options{callTimeout: DefaultCallTimeout}
	for _, opt := range opts {
		opt(&o)
	}

	return &factory{opts: o}
}

type factory struct {
	opts options
}

// New parses the talosconfig and returns a Client. Connections are opened lazily, per node.
func (f *factory) New(_ context.Context, talosconfig []byte, contextName string) (Client, error) {
	cc, err := loadContext(talosconfig, contextName)
	if err != nil {
		return nil, err
	}

	return &client{
		configContext: cc,
		opts:          f.opts,
		conns:         map[string]*talosclient.Client{},
	}, nil
}

// loadContext selects a context and returns a copy holding only the mTLS material.
// Endpoints, proxy and alternative auth methods are dropped: every node is dialled directly
// and authenticated by the client certificate alone.
func loadContext(talosconfig []byte, contextName string) (*clientconfig.Context, error) {
	if len(talosconfig) == 0 {
		return nil, errors.New("talosconfig is empty")
	}

	// The YAML error can quote the input, which holds a private key.
	cfg, err := clientconfig.FromBytes(talosconfig)
	if err != nil {
		return nil, errors.New("talosconfig is not valid YAML")
	}

	name := contextName
	if name == "" {
		name = cfg.Context
	}

	if name == "" {
		return nil, errors.New("talosconfig names no current context and none was given")
	}

	src, ok := cfg.Contexts[name]
	if !ok || src == nil {
		return nil, fmt.Errorf("context %q not found in talosconfig", name)
	}

	cc := &clientconfig.Context{
		CA:      src.CA,
		Crt:     src.Crt,
		Key:     src.Key,
		Cluster: src.Cluster,
	}

	if err := validateMTLS(cc); err != nil {
		return nil, fmt.Errorf("context %q: %w", name, err)
	}

	return cc, nil
}

func validateMTLS(cc *clientconfig.Context) error {
	switch {
	case cc.CA == "":
		return errors.New("no CA certificate; TLS verification is mandatory")
	case cc.Crt == "" || cc.Key == "":
		return errors.New("no client certificate and key; mTLS is mandatory")
	}

	ca, err := base64.StdEncoding.DecodeString(cc.CA)
	if err != nil {
		return errors.New("CA certificate is not valid base64")
	}

	if !x509.NewCertPool().AppendCertsFromPEM(ca) {
		return errors.New("CA certificate holds no PEM certificate")
	}

	if _, err := talosclient.CertificateFromConfigContext(cc); err != nil {
		return fmt.Errorf("client certificate: %w", err)
	}

	return nil
}

type client struct {
	configContext *clientconfig.Context
	opts          options

	mu     sync.Mutex
	closed bool
	conns  map[string]*talosclient.Client
}

// conn returns the cached connection to a node's apid. Nodes are dialled
// directly rather than proxied through the talosconfig endpoints, because a
// rollout reboots nodes that may be those endpoints.
func (c *client) conn(ctx context.Context, node string) (*talosclient.Client, error) {
	if node == "" {
		return nil, errors.New("node address is empty")
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.closed {
		return nil, errors.New("talos client is closed")
	}

	if tc, ok := c.conns[node]; ok {
		return tc, nil
	}

	tc, err := talosclient.New(ctx,
		talosclient.WithConfigContext(c.configContext),
		talosclient.WithEndpoints(node),
		talosclient.WithGRPCDialOptions(c.opts.dialOptions...),
	)
	if err != nil {
		return nil, fmt.Errorf("node %s: create client: %w", node, err)
	}

	c.conns[node] = tc

	return tc, nil
}

func (c *client) call(ctx context.Context, node, op string, fn func(context.Context, *talosclient.Client) error) error {
	return c.callWith(ctx, node, op, wrapError, fn)
}

func (c *client) callWith(ctx context.Context, node, op string, wrap func(node, op string, err error) error, fn func(context.Context, *talosclient.Client) error) error {
	tc, err := c.conn(ctx, node)
	if err != nil {
		return err
	}

	if _, ok := ctx.Deadline(); !ok && c.opts.callTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.opts.callTimeout)

		defer cancel()
	}

	if err := fn(ctx, tc); err != nil {
		return wrap(node, op, err)
	}

	return nil
}

// MaintenanceMode reads the machine stage over a connection that neither
// verifies the server nor presents the client certificate, as talosctl does
// with its insecure flag. The answer is trusted only to stop the controller
// from acting on the node, never to act, so a spoofed answer costs no more
// than a skipped node, and no credential or configuration crosses the
// connection.
func (c *client) MaintenanceMode(ctx context.Context, node string) (bool, error) {
	if node == "" {
		return false, errors.New("node address is empty")
	}

	if _, ok := ctx.Deadline(); !ok && c.opts.callTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.opts.callTimeout)

		defer cancel()
	}

	tc, err := talosclient.New(ctx,
		talosclient.WithMaintenanceMode(node, nil),
		talosclient.WithGRPCDialOptions(c.opts.dialOptions...),
	)
	if err != nil {
		return false, fmt.Errorf("node %s: create maintenance client: %w", node, err)
	}

	defer tc.Close()

	ms, err := safe.StateGetByID[*runtimeres.MachineStatus](ctx, tc.State(), runtimeres.MachineStatusID)
	if err != nil {
		return false, wrapError(node, "probe maintenance mode", err)
	}

	return ms.TypedSpec().Stage == runtimeres.MachineStageMaintenance, nil
}

// MachineConfig returns the bytes of the active MachineConfig resource.
// Talos loads an applied configuration into a read-only container that keeps
// the submitted bytes, and serves those bytes back, so they equal what was
// applied rather than a re-encoding.
func (c *client) MachineConfig(ctx context.Context, node string) ([]byte, error) {
	return c.readConfig(ctx, node, "read machine config", configres.ActiveID)
}

// PersistedConfig returns the bytes of the persistent MachineConfig
// resource, encoded as MachineConfig returns the active one: the bytes
// submitted by the apply that persisted it. A node without one yields
// ErrNotPersisted.
func (c *client) PersistedConfig(ctx context.Context, node string) ([]byte, error) {
	return c.readConfig(ctx, node, "read persisted machine config", configres.PersistentID)
}

func (c *client) readConfig(ctx context.Context, node, op string, id string) ([]byte, error) {
	var out []byte

	err := c.call(ctx, node, op, func(ctx context.Context, tc *talosclient.Client) error {
		mc, err := safe.StateGetByID[*configres.MachineConfig](ctx, tc.State(), id)
		if err != nil {
			if id == configres.PersistentID {
				return notPersisted(err)
			}

			return err
		}

		b, err := mc.Provider().Bytes()
		if err != nil {
			return errors.New("encode machine config")
		}

		out = b

		return nil
	})

	return out, err
}

// Apply applies cfg in NoReboot or Staged mode. Only the first line of
// ModeDetails is kept: in a dry run Talos appends a configuration diff.
func (c *client) Apply(ctx context.Context, node string, cfg []byte, mode ApplyMode, dryRun bool) (ApplyResult, error) {
	var apiMode machineapi.ApplyConfigurationRequest_Mode

	switch mode {
	case ApplyNoReboot:
		apiMode = machineapi.ApplyConfigurationRequest_NO_REBOOT
	case ApplyStaged:
		apiMode = machineapi.ApplyConfigurationRequest_STAGED
	default:
		return ApplyResult{}, fmt.Errorf("unsupported apply mode %q", mode)
	}

	return c.apply(ctx, node, &machineapi.ApplyConfigurationRequest{
		Data:   cfg,
		Mode:   apiMode,
		DryRun: dryRun,
	})
}

// ApplyTry activates cfg in TRY mode. Talos arms a timer that restores the
// configuration active at this call, then activates cfg without persisting
// it. Any later apply other than TRY, dry runs excepted, disarms the timer,
// so a Staged apply during a try leaves the tried configuration active
// until the next reboot.
func (c *client) ApplyTry(ctx context.Context, node string, cfg []byte, timeout time.Duration) (ApplyResult, error) {
	if timeout <= 0 {
		return ApplyResult{}, fmt.Errorf("try timeout must be positive, got %s", timeout)
	}

	return c.apply(ctx, node, &machineapi.ApplyConfigurationRequest{
		Data:           cfg,
		Mode:           machineapi.ApplyConfigurationRequest_TRY,
		TryModeTimeout: durationpb.New(timeout),
	})
}

// apply sends the request and maps the answer. The request is never logged
// or quoted in an error: it carries the configuration.
func (c *client) apply(ctx context.Context, node string, req *machineapi.ApplyConfigurationRequest) (ApplyResult, error) {
	var res ApplyResult

	err := c.callWith(ctx, node, "apply configuration", wrapApplyError, func(ctx context.Context, tc *talosclient.Client) error {
		resp, err := tc.ApplyConfiguration(ctx, req)
		if err != nil {
			return err
		}

		if len(resp.GetMessages()) == 0 {
			return errors.New("empty apply response")
		}

		res = applyResult(resp.GetMessages()[0])

		return nil
	})

	return res, err
}

func applyResult(m *machineapi.ApplyConfiguration) ApplyResult {
	res := ApplyResult{
		Mode:        apiModeName(m.GetMode()),
		ModeDetails: firstLine(m.GetModeDetails()),
	}

	if w := m.GetWarnings(); len(w) > 0 {
		res.Warnings = slices.Clone(w)
	}

	return res
}

func apiModeName(m machineapi.ApplyConfigurationRequest_Mode) string {
	switch m {
	case machineapi.ApplyConfigurationRequest_NO_REBOOT:
		return string(ApplyNoReboot)
	case machineapi.ApplyConfigurationRequest_STAGED:
		return string(ApplyStaged)
	default:
		return m.String()
	}
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")

	return strings.TrimSpace(line)
}

// systemContainerd is where talosctl upgrade pulls the installer by default
// (--namespace system), and where LifecycleService.Upgrade looks for it: the
// upgrade does not pull, it fails when the image is missing.
var systemContainerd = &common.ContainerdInstance{
	Driver:    common.ContainerDriver_CRI,
	Namespace: common.ContainerdNamespace_NS_SYSTEM,
}

// PullImage pulls the image with ImageService.Pull and waits for the stream
// to report the pulled name.
func (c *client) PullImage(ctx context.Context, node, image string) error {
	return c.call(ctx, node, "pull image", func(ctx context.Context, tc *talosclient.Client) error {
		stream, err := tc.ImageService().Pull(ctx, &machineapi.ImageServicePullRequest{
			Containerd: systemContainerd,
			ImageRef:   image,
		})
		if err != nil {
			return err
		}

		return pullResult(stream.Recv, progressFrom(ctx))
	})
}

// pullResult reads a pull stream until it names the pulled image, reporting
// the bytes pulled so far.
func pullResult(recv func() (*machineapi.ImageServicePullResponse, error), report ProgressFunc) error {
	var progress pullProgress

	for {
		resp, err := recv()
		if errors.Is(err, io.EOF) {
			return errors.New("pull stream ended without the pulled image name")
		}

		if err != nil {
			return err
		}

		if resp.GetName() != "" {
			return nil
		}

		if pp := resp.GetPullProgress(); pp != nil {
			report(progress.add(pp))
		}
	}
}

// Upgrade runs LifecycleService.Upgrade as talosctl upgrade does in Talos
// 1.14, without its reboot.
func (c *client) Upgrade(ctx context.Context, node, image string) error {
	return c.call(ctx, node, "upgrade", func(ctx context.Context, tc *talosclient.Client) error {
		stream, err := tc.LifecycleService().Upgrade(ctx, &machineapi.LifecycleServiceUpgradeRequest{
			Containerd: systemContainerd,
			Source:     &machineapi.InstallArtifactsSource{ImageName: image},
		})
		if err != nil {
			return err
		}

		return upgradeResult(stream.Recv, progressFrom(ctx))
	})
}

// upgradeResult reads an upgrade stream to its exit code. The stream carries
// progress messages and ends with the installer's exit code; Talos reports a
// non-zero code in the stream, not as an error, so it becomes ErrUpgradeFailed
// here. A stream that ends without one is a transport failure: the install
// may or may not have run, and the inactive slot is safe to install again.
// Each progress message is reported sanitized, as the error's last line is.
func upgradeResult(recv func() (*machineapi.LifecycleServiceUpgradeResponse, error), report ProgressFunc) error {
	var last string

	for {
		resp, err := recv()
		if errors.Is(err, io.EOF) {
			return errors.New("upgrade stream ended without an exit code")
		}

		if err != nil {
			return err
		}

		progress := resp.GetProgress()
		if msg := progress.GetMessage(); msg != "" {
			last = msg
			report(sanitize(msg))
		}

		if _, ok := progress.GetResponse().(*machineapi.LifecycleServiceInstallProgress_ExitCode); !ok {
			continue
		}

		if code := progress.GetExitCode(); code != 0 {
			return &upgradeError{code: code, last: sanitize(firstLine(last))}
		}

		return nil
	}
}

// Reboot requests a default-mode reboot. Talos answers before it goes down.
func (c *client) Reboot(ctx context.Context, node string) error {
	return c.call(ctx, node, "reboot", func(ctx context.Context, tc *talosclient.Client) error {
		return tc.Reboot(ctx)
	})
}

// MetaValue reads the MetaKey resource of the key. Talos creates the
// resource only for a key that holds a value.
func (c *client) MetaValue(ctx context.Context, node string, key uint8) (string, bool, error) {
	var (
		value string
		found bool
	)

	err := c.call(ctx, node, "read meta key", func(ctx context.Context, tc *talosclient.Client) error {
		r, err := safe.StateGetByID[*runtimeres.MetaKey](ctx, tc.State(), runtimeres.MetaKeyTagToID(key))
		if err != nil {
			if state.IsNotFoundError(err) {
				return nil
			}

			return err
		}

		value, found = r.TypedSpec().Value, true

		return nil
	})

	return value, found, err
}

// WriteMeta writes the key through MachineService.MetaWrite.
func (c *client) WriteMeta(ctx context.Context, node string, key uint8, value []byte) error {
	return c.call(ctx, node, "write meta key", func(ctx context.Context, tc *talosclient.Client) error {
		return tc.MetaWrite(ctx, key, value)
	})
}

// EtcdForfeitLeadership asks the member on the node to hand leadership to
// another member. Talos answers without error when the member does not lead.
func (c *client) EtcdForfeitLeadership(ctx context.Context, node string) error {
	return c.call(ctx, node, "forfeit etcd leadership", func(ctx context.Context, tc *talosclient.Client) error {
		_, err := tc.EtcdForfeitLeadership(ctx, &machineapi.EtcdForfeitLeadershipRequest{})

		return err
	})
}

// Version returns the tag of the Talos version the node runs, such as v1.14.1.
func (c *client) Version(ctx context.Context, node string) (string, error) {
	var tag string

	err := c.call(ctx, node, "read version", func(ctx context.Context, tc *talosclient.Client) error {
		resp, err := tc.Version(ctx)
		if err != nil {
			return err
		}

		tag, err = versionTag(resp.GetMessages())

		return err
	})

	return tag, err
}

func versionTag(msgs []*machineapi.Version) (string, error) {
	if len(msgs) == 0 || msgs[0].GetVersion() == nil {
		return "", errors.New("empty version response")
	}

	tag := strings.TrimSpace(msgs[0].GetVersion().GetTag())
	if tag == "" {
		return "", errors.New("version tag is empty")
	}

	return tag, nil
}

// BootID reads the BootID resource, which Talos fills from
// /proc/sys/kernel/random/boot_id. talosctl reads the file instead, which
// needs os:admin; the resource is readable with os:reader.
func (c *client) BootID(ctx context.Context, node string) (string, error) {
	var id string

	err := c.call(ctx, node, "read boot id", func(ctx context.Context, tc *talosclient.Client) error {
		r, err := safe.StateGetByID[*runtimeres.BootID](ctx, tc.State(), runtimeres.BootIDID)
		if err != nil {
			return err
		}

		id = strings.TrimSpace(r.TypedSpec().BootID)
		if id == "" {
			return errors.New("boot id is empty")
		}

		return nil
	})

	return id, err
}

// Health reads MachineStatus and lists services that are neither running nor
// finished, or whose health check reports unhealthy. Services without a health
// check report Unknown and count as healthy while running, as in talosctl.
func (c *client) Health(ctx context.Context, node string) (NodeHealth, error) {
	var h NodeHealth

	err := c.call(ctx, node, "read health", func(ctx context.Context, tc *talosclient.Client) error {
		ms, err := safe.StateGetByID[*runtimeres.MachineStatus](ctx, tc.State(), runtimeres.MachineStatusID)
		if err != nil {
			return err
		}

		h.Stage = ms.TypedSpec().Stage.String()
		h.Ready = ms.TypedSpec().Status.Ready

		resp, err := tc.ServiceList(ctx)
		if err != nil {
			return err
		}

		for _, m := range resp.GetMessages() {
			h.UnhealthyServices = append(h.UnhealthyServices, unhealthyServices(m.GetServices())...)
			h.Kubernetes = h.Kubernetes || runsKubernetes(m.GetServices())
		}

		h.UnhealthyContainers, err = unhealthyContainers(ctx, tc.State())

		return err
	})

	return h, err
}

func runsKubernetes(svcs []*machineapi.ServiceInfo) bool {
	return slices.ContainsFunc(svcs, func(s *machineapi.ServiceInfo) bool {
		return s.GetId() == "kubelet" || s.GetId() == "etcd"
	})
}

func unhealthyServices(svcs []*machineapi.ServiceInfo) []string {
	var out []string

	for _, s := range svcs {
		health := s.GetHealth()
		switch s.GetState() {
		case "Running":
			if !health.GetUnknown() && !health.GetHealthy() {
				out = append(out, s.GetId())
			}
		case "Finished":
			// A run-once service, such as an extension that prepares storage
			// at boot, ends here after a successful run and stays here.
		default:
			out = append(out, s.GetId())
		}
	}

	slices.Sort(out)

	return out
}

// EtcdMembers lists members from the node's local etcd member. A cluster-wide
// list makes Talos build an etcd client from Kubernetes endpoints, which would
// tie this call to the Kubernetes API.
func (c *client) EtcdMembers(ctx context.Context, node string) ([]EtcdMember, error) {
	var members []EtcdMember

	err := c.call(ctx, node, "list etcd members", func(ctx context.Context, tc *talosclient.Client) error {
		resp, err := tc.EtcdMemberList(ctx, &machineapi.EtcdMemberListRequest{QueryLocal: true})
		if err != nil {
			return err
		}

		for _, m := range resp.GetMessages() {
			for _, mem := range m.GetMembers() {
				members = append(members, EtcdMember{
					ID:       mem.GetId(),
					Hostname: mem.GetHostname(),
					Learner:  mem.GetIsLearner(),
				})
			}
		}

		return nil
	})

	return members, err
}

// EtcdHealthy is true when the member answers EtcdStatus with no errors,
// the column talosctl etcd status prints, and no etcd alarm names it. An
// alarm such as NOSPACE leaves the member answering while it refuses
// writes, so the status alone would pass it. An error from either call
// returns false with the error.
func (c *client) EtcdHealthy(ctx context.Context, node string) (bool, error) {
	healthy := false

	err := c.call(ctx, node, "read etcd status", func(ctx context.Context, tc *talosclient.Client) error {
		resp, err := tc.EtcdStatus(ctx)
		if err != nil {
			return err
		}

		msgs := resp.GetMessages()
		if len(msgs) == 0 || msgs[0].GetMemberStatus() == nil {
			return errors.New("empty etcd status response")
		}

		ms := msgs[0].GetMemberStatus()
		if len(ms.GetErrors()) > 0 {
			return nil
		}

		alarms, err := tc.EtcdAlarmList(ctx)
		if err != nil {
			return err
		}

		healthy = !memberAlarmed(alarms.GetMessages(), ms.GetMemberId())

		return nil
	})

	return healthy, err
}

func memberAlarmed(alarms []*machineapi.EtcdAlarm, memberID uint64) bool {
	for _, a := range alarms {
		for _, ma := range a.GetMemberAlarms() {
			if ma.GetMemberId() == memberID {
				return true
			}
		}
	}

	return false
}

// Close closes every node connection. Further calls fail.
func (c *client) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.closed = true

	var errs []error

	for node, tc := range c.conns {
		if err := tc.Close(); err != nil {
			errs = append(errs, fmt.Errorf("node %s: %w", node, err))
		}
	}

	c.conns = map[string]*talosclient.Client{}

	return errors.Join(errs...)
}
