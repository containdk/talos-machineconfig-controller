package oneshot

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr/testr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	clocktesting "k8s.io/utils/clock/testing"

	"github.com/containdk/talos-machineconfig-controller/internal/talos"
	"github.com/containdk/talos-machineconfig-controller/internal/talos/fake"
	"github.com/containdk/talos-machineconfig-controller/pkg/machineconfig"
)

const (
	addr = "192.0.2.10"

	oldInstaller = "registry.example/installer:v1.14.7@sha256:c2ea1eb57a282dc4b147a4fca59efa43dc493f463c3f25f893aae2b56cf7aa81"
	newInstaller = "registry.example/installer:v1.14.8@sha256:7d226f055d7d7ef57d3334960fa770a0e88f385442c3c3bae2bca86b258c4b5d"
)

// config is a tokenized configuration without Kubernetes that runs image.
func config(role, installer, image, extra string) string {
	return `version: v1alpha1
machine:
  type: ` + role + `
  token: ${talos-secret:trustdinfo.token}
  ca:
    crt: ${talos-secret:certs.os.crt}
    key: ` + map[string]string{"controlplane": "${talos-secret:certs.os.key}", "worker": `""`}[role] + `
cluster: {}
---
apiVersion: v1alpha1
kind: UnattendedInstallConfig
installer:
  image: ` + installer + `
provisioning:
  diskSelector:
    match: disk.dev_path == "/dev/vda"
---
apiVersion: v1alpha1
kind: ContainerConfig
name: web
image: ` + image + `
` + extra
}

const (
	imageA = "docker.io/library/busybox:1.36"
	imageB = "docker.io/library/busybox:1.37"

	// userVolume needs a reboot.
	userVolume = `---
apiVersion: v1alpha1
kind: UserVolumeConfig
name: data
provisioning:
  diskSelector:
    match: "!system_disk"
  minSize: 1GB
`
)

type fixture struct {
	t     *testing.T
	talos *fake.Fake
	clock *clocktesting.FakeClock
	o     Options
	out   *bytes.Buffer
	role  string
	// passes counts the waits, and stopAfter ends the run at that one.
	passes, stopAfter int
}

var errStopped = errors.New("stopped by the test")

func newFixture(t *testing.T, role string) *fixture {
	t.Helper()
	dir := t.TempDir()
	f := &fixture{t: t, talos: fake.New(), clock: clocktesting.NewFakeClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)), out: &bytes.Buffer{}, role: role}
	f.talos.SetClock(f.clock.Now)
	f.talos.SetAutoRecover(true)
	f.o = Options{
		Cluster:      "edge",
		ConfigDir:    filepath.Join(dir, "config"),
		Talosconfig:  filepath.Join(dir, "talosconfig"),
		TalosSecrets: filepath.Join(dir, "talos-secrets.yaml"),
		StateFile:    filepath.Join(dir, "state.json"),
		Talos:        registry{f.talos},
		Log:          testr.New(t),
		Out:          f.out,
		clock:        f.clock,
		wait: func(ctx context.Context, d time.Duration, wake <-chan struct{}) error {
			if f.passes++; f.passes == f.stopAfter {
				return errStopped
			}
			require.Less(t, f.passes, 2000, "the run does not end")
			f.clock.Step(d)
			f.talos.ExpireTries(f.clock.Now())
			// An operation runs in a goroutine of its own.
			select {
			case <-wake:
			case <-time.After(2 * time.Millisecond):
			}
			return ctx.Err()
		},
	}
	require.NoError(t, os.MkdirAll(filepath.Join(f.o.ConfigDir, "n1"), 0o750))
	f.write(f.o.Talosconfig, "context: edge")
	f.write(f.o.TalosSecrets, string(machineconfig.PlaceholderSecrets()))
	f.write(filepath.Join(f.o.ConfigDir, "n1", "node.yaml"), "name: n1\nrole: "+role+"\naddress: "+addr+"\n")
	f.desire(config(role, oldInstaller, imageA, ""))
	f.addNode(addr, config(role, oldInstaller, imageA, ""))
	return f
}

// registry gives the fake the tag of an installer that is named by digest
// alone, since the fake reads the version from the tag.
type registry struct{ *fake.Fake }

func (r registry) New(ctx context.Context, talosconfig []byte, name string) (talos.Client, error) {
	c, err := r.Fake.New(ctx, talosconfig, name)
	return registryClient{c}, err
}

type registryClient struct{ talos.Client }

func tagged(image string) string {
	_, digest, _ := strings.Cut(image, "@")
	for _, known := range []string{oldInstaller, newInstaller} {
		if strings.HasSuffix(known, digest) {
			return known
		}
	}
	return image
}

func (c registryClient) PullImage(ctx context.Context, node, image string) error {
	return c.Client.PullImage(ctx, node, tagged(image))
}

func (c registryClient) Upgrade(ctx context.Context, node, image string) error {
	return c.Client.Upgrade(ctx, node, tagged(image))
}

func (f *fixture) write(path, content string) {
	f.t.Helper()
	require.NoError(f.t, os.WriteFile(path, []byte(content), 0o600))
}

func (f *fixture) desire(cfg string) {
	f.t.Helper()
	f.write(filepath.Join(f.o.ConfigDir, "n1", "machineconfig.yaml"), cfg)
}

func (f *fixture) resolve(cfg string) []byte {
	f.t.Helper()
	b, err := machineconfig.Resolve([]byte(cfg), machineconfig.Secrets{TalosSecrets: machineconfig.PlaceholderSecrets()})
	require.NoError(f.t, err)
	return b
}

func (f *fixture) addNode(addr, cfg string) {
	f.t.Helper()
	n := fake.HealthyNode(f.resolve(cfg))
	n.Version = "v1.14.7"
	f.talos.AddNode(addr, n)
}

func (f *fixture) node() fake.Node {
	f.t.Helper()
	n, ok := f.talos.Node(addr)
	require.True(f.t, ok)
	return n
}

// methods lists the calls of the node that change it, in order.
func (f *fixture) methods() []fake.Method {
	var out []fake.Method
	for _, op := range f.talos.Ops() {
		switch op.Method {
		case fake.MethodApply, fake.MethodApplyTry, fake.MethodUpgrade, fake.MethodReboot, fake.MethodWriteMeta:
			if !op.DryRun {
				out = append(out, op.Method)
			}
		}
	}
	return out
}

// digest is the rollout digest the plan prints.
func (f *fixture) digest() string {
	f.t.Helper()
	f.out.Reset()
	require.NoError(f.t, Plan(f.t.Context(), f.o))
	line, _, _ := strings.Cut(f.out.String(), "\n")
	_, digest, ok := strings.Cut(line, "digest ")
	require.True(f.t, ok, line)
	return digest
}

func TestPlanChangesNothing(t *testing.T) {
	f := newFixture(t, "controlplane")
	f.desire(config("controlplane", oldInstaller, imageB, ""))

	require.NoError(t, Plan(t.Context(), f.o))
	assert.Contains(t, f.out.String(), "n1: 1 change(s), live")
	assert.Contains(t, f.out.String(), "ContainerConfig")
	assert.Contains(t, f.out.String(), "apply changes 1 node(s) without a reboot")
	assert.NotContains(t, f.out.String(), imageB, "a plan names paths, never values")
	assert.Empty(t, f.methods())
	assert.NoFileExists(t, f.o.StateFile)
}

func TestPlanInSync(t *testing.T) {
	f := newFixture(t, "worker")
	require.NoError(t, Plan(t.Context(), f.o))
	assert.Contains(t, f.out.String(), "nothing to apply")
}

func TestApplyLiveChange(t *testing.T) {
	f := newFixture(t, "controlplane")
	desired := config("controlplane", oldInstaller, imageB, "")
	f.desire(desired)
	boot := f.node().BootID

	require.NoError(t, Apply(t.Context(), f.o))
	n := f.node()
	assert.Equal(t, []fake.Method{fake.MethodApplyTry, fake.MethodApply}, f.methods(), "tried, then committed")
	assert.YAMLEq(t, firstDoc(f.resolve(desired)), firstDoc(n.Persisted))
	assert.Contains(t, string(n.Persisted), imageB)
	assert.Equal(t, boot, n.BootID, "no reboot")

	f.talos.ResetOps()
	require.NoError(t, Apply(t.Context(), f.o))
	assert.Empty(t, f.methods(), "a second run has nothing to do")
}

func firstDoc(b []byte) string {
	doc, _, _ := strings.Cut(string(b), "\n---\n")
	return doc
}

func TestStateFileHoldsNoSecret(t *testing.T) {
	f := newFixture(t, "controlplane")
	f.desire(config("controlplane", oldInstaller, imageA, userVolume))
	require.ErrorIs(t, Apply(t.Context(), f.o), ErrAwaitingApproval, "a rollout with a snapshot is left open")

	b, err := os.ReadFile(f.o.StateFile)
	require.NoError(t, err)
	assert.Contains(t, string(b), "ConfigMap/local/edge-snapshot-")
	assert.NotContains(t, string(b), "Secret/")
	assert.NotContains(t, string(b), "TalosCluster/")
	for line := range strings.Lines(string(machineconfig.PlaceholderSecrets())) {
		if _, v, ok := strings.Cut(strings.TrimSpace(line), ": "); ok && len(v) > 12 {
			assert.NotContains(t, string(b), strings.Trim(v, `"`))
		}
	}
	info, err := os.Stat(f.o.StateFile)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}

func TestApplyRebootNeedsApproval(t *testing.T) {
	f := newFixture(t, "worker")
	f.desire(config("worker", oldInstaller, imageA, userVolume))
	digest := f.digest()
	assert.Contains(t, f.out.String(), "needs a reboot")
	boot := f.node().BootID

	err := Apply(t.Context(), f.o)
	require.ErrorIs(t, err, ErrAwaitingApproval)
	assert.Contains(t, err.Error(), digest, "the plan prints the digest apply asks for")
	assert.Empty(t, f.methods())

	f.o.Approval = "sha256:" + strings.Repeat("0", 64)
	require.ErrorIs(t, Apply(t.Context(), f.o), ErrAwaitingApproval, "another digest approves nothing")
	assert.Empty(t, f.methods())

	f.o.Approval = digest
	require.NoError(t, Apply(t.Context(), f.o))
	assert.NotEqual(t, boot, f.node().BootID)
	assert.Contains(t, string(f.node().Persisted), "UserVolumeConfig")
	assert.Equal(t, fake.MethodWriteMeta, f.methods()[0], "the use of the approval is recorded on the node first")
}

func TestApplyUpgrade(t *testing.T) {
	f := newFixture(t, "controlplane")
	f.desire(config("controlplane", newInstaller, imageB, ""))
	f.o.Approval = f.digest()

	require.NoError(t, Apply(t.Context(), f.o))
	n := f.node()
	assert.Equal(t, "v1.14.8", n.Version)
	assert.Contains(t, string(n.Persisted), imageB)
	assert.Contains(t, f.methods(), fake.MethodUpgrade)
}

func TestApplyUnhealthyContainerIsNotCommitted(t *testing.T) {
	f := newFixture(t, "controlplane")
	f.desire(config("controlplane", oldInstaller, imageB, ""))
	f.o.HealthTimeout = time.Minute
	wait := f.o.wait
	f.o.wait = func(ctx context.Context, d time.Duration, wake <-chan struct{}) error {
		f.talos.UpdateNode(addr, func(n *fake.Node) {
			n.Health.UnhealthyContainers = nil
			if bytes.Contains(n.Active, []byte(imageB)) {
				n.Health.UnhealthyContainers = []string{"web"}
			}
		})
		return wait(ctx, d, wake)
	}

	require.ErrorContains(t, Apply(t.Context(), f.o), "containers not healthy: web")
	assert.NotContains(t, f.methods(), fake.MethodApply, "never committed")
	assert.NotContains(t, string(f.node().Persisted), imageB)

	// The way out that docs/oneshot.md section 3.1 describes.
	f.desire(config("controlplane", oldInstaller, imageA, ""))
	require.ErrorContains(t, Apply(t.Context(), f.o), "NodeFailed", "a corrected configuration waits")
	require.NoError(t, f.talos.RevertTry(addr))
	require.NoError(t, os.Rename(f.o.StateFile, f.o.StateFile+".failed"))
	require.NoError(t, Apply(t.Context(), f.o))
}

// A run that dies between any two passes is continued by the next one, and
// the change is committed exactly once.
func TestApplyContinuesAfterAnInterruption(t *testing.T) {
	for stop := 1; stop < 12; stop++ {
		f := newFixture(t, "controlplane")
		f.desire(config("controlplane", oldInstaller, imageB, ""))
		f.stopAfter = stop
		err := Apply(t.Context(), f.o)
		if err != nil {
			require.ErrorIs(t, err, errStopped)
			require.NoError(t, Apply(t.Context(), f.o), "stopped at wait %d", stop)
		}
		assert.Equal(t, []fake.Method{fake.MethodApplyTry, fake.MethodApply}, f.methods(), "stopped at wait %d", stop)
	}
}

// A new process cannot tell what happened to a worker that was going down, so
// the rollout is held as in the controller, and --resume continues it.
func TestApplyHoldsAfterAnInterruptedReboot(t *testing.T) {
	f := newFixture(t, "worker")
	f.talos.SetAutoRecover(false)
	f.desire(config("worker", oldInstaller, imageA, userVolume))
	f.o.Approval = f.digest()
	wait := f.o.wait
	f.o.wait = func(ctx context.Context, d time.Duration, wake <-chan struct{}) error {
		if f.node().Unreachable {
			return errStopped
		}
		return wait(ctx, d, wake)
	}
	require.ErrorIs(t, Apply(t.Context(), f.o), errStopped)
	require.NoError(t, f.talos.CompleteReboot(addr))
	f.o.wait = wait

	err := Apply(t.Context(), f.o)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "TakeoverUnverified")

	f.o.Resume = true
	require.NoError(t, Apply(t.Context(), f.o))
	assert.Contains(t, string(f.node().Active), "UserVolumeConfig")
}

func TestUnreachableNodeIsAnError(t *testing.T) {
	f := newFixture(t, "worker")
	f.talos.SetReachable(addr, false)
	for name, run := range map[string]func(context.Context, Options) error{"plan": Plan, "apply": Apply} {
		err := run(t.Context(), f.o)
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), "n1", name)
	}
}

func TestInvalidConfigurationIsAnError(t *testing.T) {
	f := newFixture(t, "worker")
	f.desire("version: v1alpha1\nnonsense: true\n")
	require.Error(t, Plan(t.Context(), f.o))
	require.Error(t, Apply(t.Context(), f.o))
	assert.Empty(t, f.methods())
}

func TestOptionsAreChecked(t *testing.T) {
	f := newFixture(t, "worker")
	for name, change := range map[string]func(*Options){
		"cluster name": func(o *Options) { o.Cluster = "Not/A Name" },
		"config dir":   func(o *Options) { o.ConfigDir += "-missing" },
		"talosconfig":  func(o *Options) { o.Talosconfig += "-missing" },
		"secrets":      func(o *Options) { o.TalosSecrets += "-missing" },
	} {
		o := f.o
		change(&o)
		require.Error(t, Plan(t.Context(), o), name)
	}
}
