//go:build e2e

// Package standalone runs the oneshot command against one Talos node without
// Kubernetes, in a virtual machine the test creates and removes.
// test/e2e/README.md describes the scenario.
package standalone

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/api/machine"
	talosclient "github.com/siderolabs/talos/pkg/machinery/client"
	clientconfig "github.com/siderolabs/talos/pkg/machinery/client/config"
	taloscfg "github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"github.com/siderolabs/talos/pkg/machinery/role"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v4"

	"github.com/containdk/talos-machineconfig-controller/internal/talos"
	"github.com/containdk/talos-machineconfig-controller/pkg/machineconfig"
)

const (
	repoRoot = "../../.."

	talosFrom = "v1.14.7"

	// The Image Factory's installer without extensions.
	installer     = "factory.talos.dev/metal-installer/376567988ad370138ad8b2698212367b8edcb69b5fd68c80be1f2ec7d603b4ba"
	installerFrom = installer + ":" + talosFrom + "@sha256:c2ea1eb57a282dc4b147a4fca59efa43dc493f463c3f25f893aae2b56cf7aa81"

	webImage = "docker.io/library/busybox:1.37"

	exitAwaitingApproval = 3
)

// upgrades are the Talos releases the node can be upgraded to, with their
// installer digests, by the value of E2E_TALOS. A step to 1.15 needs a build
// with the 1.15 library, which make test-e2e-standalone arranges. Move it to
// v1.15.0 once that is released.
var upgrades = map[string]struct{ version, digest string }{
	"1.14": {"v1.14.8", "sha256:7d226f055d7d7ef57d3334960fa770a0e88f385442c3c3bae2bca86b258c4b5d"},
	"1.15": {"v1.15.0-rc.0", "sha256:53d3b1b49c9a6f15607c87a9cf67b29719b5958489ddb943f878290824cad618"},
}

// nodeConfig is the node's tokenized configuration: no cluster, and one
// container that serves page on port 8080. A kernel started by kexec corrupted
// its memory in QEMU on macOS, so the node reboots through its firmware.
func nodeConfig(installer, image, page string) string {
	return fmt.Sprintf(`version: v1alpha1
machine:
  type: controlplane
  token: ${talos-secret:trustdinfo.token}
  ca:
    crt: ${talos-secret:certs.os.crt}
    key: ${talos-secret:certs.os.key}
  certSANs:
    - 127.0.0.1
  sysctls:
    kernel.kexec_load_disabled: "1"
cluster: {}
---
apiVersion: v1alpha1
kind: UnattendedInstallConfig
installer:
  image: %s
provisioning:
  diskSelector:
    match: disk.dev_path == "/dev/vda"
---
apiVersion: v1alpha1
kind: ContainerConfig
name: web
image: %s
args: ["sh", "-c", "mkdir -p /tmp/www && echo %s > /tmp/www/index.html && exec httpd -f -p 8080 -h /tmp/www"]
mounts:
  - tmpfs:
      destination: /tmp
network:
  mode: host
`, installer, image, page)
}

type suite struct {
	dir, binary string
	// talosTo and installerTo are the upgrade target.
	talosTo, installerTo string
	vm                   vm
	bundle               []byte
	talos                talos.Client
}

func TestStandalone(t *testing.T) {
	target := os.Getenv("E2E_TALOS")
	if target == "" {
		target = "1.14"
	}
	to, ok := upgrades[target]
	require.True(t, ok, "E2E_TALOS is %q; it takes 1.14 or 1.15", target)
	dir := os.Getenv("E2E_WORKDIR")
	if dir == "" {
		dir = t.TempDir()
	}
	dir, err := filepath.Abs(dir)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "config", "n1"), 0o750))
	s := &suite{dir: dir, binary: filepath.Join(dir, "oneshot"), talosTo: to.version, installerTo: installer + ":" + to.version + "@" + to.digest}
	t.Logf("Talos %s, upgraded to %s", talosFrom, s.talosTo)
	build := exec.CommandContext(t.Context(), "go", "build", "-o", s.binary, "./cmd/oneshot")
	build.Dir = repoRoot
	out, err := build.CombinedOutput()
	require.NoError(t, err, "%s", out)
	s.vm = startVM(t, dir)
	s.credentials(t)

	for _, step := range []struct {
		name string
		run  func(*testing.T)
	}{
		{"provision a node without Kubernetes", s.provision},
		{"the installed node is in sync", s.inSync},
		{"a container change is applied live", s.liveChange},
		{"an image that does not exist is not kept", s.badImage},
		{"a Talos upgrade waits for approval", s.upgradeNeedsApproval},
		{"an approved Talos upgrade", s.upgrade},
		{"the upgraded node is in sync", s.inSync},
		{"a container change after the upgrade", s.liveChangeAfterUpgrade},
	} {
		// Each step starts from the state the one before left.
		if !t.Run(step.name, step.run) {
			t.FailNow()
		}
	}
}

// credentials creates the node's secrets and a talosconfig for it.
func (s *suite) credentials(t *testing.T) {
	t.Helper()
	contract, err := taloscfg.ParseContractFromVersion(talosFrom)
	require.NoError(t, err)
	bundle, err := secrets.NewBundle(secrets.NewClock(), contract)
	require.NoError(t, err)
	s.bundle, err = yaml.Marshal(bundle)
	require.NoError(t, err)
	s.write(t, "talos-secrets.yaml", s.bundle)

	cert, err := bundle.GenerateTalosAPIClientCertificate(role.MakeSet(role.Admin))
	require.NoError(t, err)
	talosconfig, err := clientconfig.NewConfig("tmcc-e2e", []string{s.vm.talosAddr}, bundle.Certs.OS.Crt, cert).Bytes()
	require.NoError(t, err)
	s.write(t, "talosconfig", talosconfig)
	s.talos, err = talos.NewFactory(talos.WithCallTimeout(5*time.Second)).New(t.Context(), talosconfig, "")
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.talos.Close() })
	s.write(t, "config/n1/node.yaml", []byte("name: n1\nrole: controlplane\naddress: "+s.vm.talosAddr+"\n"))
}

func (s *suite) write(t *testing.T, name string, b []byte) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(s.dir, name), b, 0o600))
}

func (s *suite) desire(t *testing.T, cfg string) {
	t.Helper()
	s.write(t, "config/n1/machineconfig.yaml", []byte(cfg))
}

// oneshot runs the command as an operator does and returns its output and
// exit code.
func (s *suite) oneshot(t *testing.T, command string, args ...string) (string, int) {
	t.Helper()
	path := func(name string) string { return filepath.Join(s.dir, name) }
	all := append([]string{
		command, "--cluster-name", "tmcc-e2e", "--config-dir", path("config"), "--talosconfig", path("talosconfig"),
		"--talos-secrets", path("talos-secrets.yaml"), "--state", path("state.json"), "--timeout", "15m",
	}, args...)
	log, err := os.OpenFile(path("oneshot.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	defer func() { _ = log.Close() }()
	var out, stderr bytes.Buffer
	cmd := exec.CommandContext(t.Context(), s.binary, all...)
	cmd.Stdout, cmd.Stderr = &out, io.MultiWriter(log, &stderr)
	began := time.Now()
	err = cmd.Run()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		require.NoError(t, err)
	}
	last := ""
	for line := range strings.Lines(stderr.String()) {
		if strings.HasPrefix(line, "oneshot: ") {
			last = line
		}
	}
	code := cmd.ProcessState.ExitCode()
	t.Logf("oneshot %s %s: exit %d after %s\n%s%s", command, strings.Join(args, " "), code, time.Since(began).Round(time.Second), out.String(), last)
	return out.String() + last, code
}

// page is what the container serves, or "" while it does not.
func (s *suite) page(ctx context.Context) string {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+s.vm.webAddr+"/", nil)
	if err != nil {
		return ""
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return ""
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return strings.TrimSpace(string(b))
}

func (s *suite) serves(t *testing.T, page string) {
	t.Helper()
	require.Eventually(t, func() bool { return s.page(t.Context()) == page }, time.Minute, time.Second, "the container serves %s", page)
	t.Logf("the container serves %q", page)
}

func (s *suite) bootID(t *testing.T) string {
	t.Helper()
	id, err := s.talos.BootID(t.Context(), s.vm.talosAddr)
	require.NoError(t, err)
	require.NotEmpty(t, id)
	return id
}

func (s *suite) version(t *testing.T) string {
	t.Helper()
	v, err := s.talos.Version(t.Context(), s.vm.talosAddr)
	require.NoError(t, err)
	return v
}

func (s *suite) provision(t *testing.T) {
	cfg := nodeConfig(installerFrom, webImage, "one")
	s.desire(t, cfg)
	resolved, err := machineconfig.Resolve([]byte(cfg), machineconfig.Secrets{TalosSecrets: s.bundle})
	require.NoError(t, err)

	c, err := talosclient.New(t.Context(), talosclient.WithMaintenanceMode(s.vm.talosAddr, nil), talosclient.WithEndpoints(s.vm.talosAddr))
	require.NoError(t, err)
	defer func() { _ = c.Close() }()
	var last error
	require.Eventually(t, func() bool {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		_, last = c.ApplyConfiguration(ctx, &machine.ApplyConfigurationRequest{Data: resolved})
		return last == nil
	}, 3*time.Minute, 2*time.Second, "the node takes its first configuration")

	require.Eventually(t, func() bool {
		h, err := s.talos.Health(t.Context(), s.vm.talosAddr)
		if err != nil {
			last = err
			return false
		}
		last = fmt.Errorf("stage %s, ready %t, unhealthy services %v, containers %v", h.Stage, h.Ready, h.UnhealthyServices, h.UnhealthyContainers)
		return h.Stage == "running" && h.Ready && len(h.UnhealthyServices) == 0 && len(h.UnhealthyContainers) == 0
	}, 5*time.Minute, 2*time.Second, "the node installs and becomes healthy")
	assert.Equal(t, talosFrom, s.version(t))
	s.serves(t, "one")
}

func (s *suite) inSync(t *testing.T) {
	out, code := s.oneshot(t, "plan")
	require.Zero(t, code)
	assert.Contains(t, out, "nothing to apply")
}

func (s *suite) live(t *testing.T, cfg, page string) {
	t.Helper()
	boot := s.bootID(t)
	s.desire(t, cfg)
	out, code := s.oneshot(t, "plan")
	require.Zero(t, code)
	assert.Contains(t, out, "without a reboot")
	_, code = s.oneshot(t, "apply", "--stabilization-period", "10s")
	require.Zero(t, code)
	s.serves(t, page)
	assert.Equal(t, boot, s.bootID(t), "the node did not reboot")
	s.persists(t, "echo "+page+" ")
}

// persists checks the configuration the next boot loads, which a try alone
// does not change.
func (s *suite) persists(t *testing.T, want string) {
	t.Helper()
	b, err := s.talos.PersistedConfig(t.Context(), s.vm.talosAddr)
	require.NoError(t, err)
	assert.True(t, bytes.Contains(b, []byte(want)), "the persisted configuration holds the change")
}

func (s *suite) liveChange(t *testing.T) {
	s.live(t, nodeConfig(installerFrom, webImage, "two"), "two")
}

func (s *suite) badImage(t *testing.T) {
	boot := s.bootID(t)
	s.desire(t, nodeConfig(installerFrom, "docker.io/library/busybox:tmcc-e2e-missing", "broken"))
	out, code := s.oneshot(t, "apply", "--stabilization-period", "10s", "--health-timeout", "30s")
	require.Equal(t, 1, code)
	assert.Contains(t, out, "containers not healthy: web")
	s.persists(t, "echo two ")

	// The way out that docs/oneshot.md section 3.1 describes.
	require.Eventually(t, func() bool {
		b, err := s.talos.MachineConfig(t.Context(), s.vm.talosAddr)
		return err == nil && bytes.Contains(b, []byte("echo two "))
	}, 5*time.Minute, 2*time.Second, "the node reverts the change by itself")
	t.Log("the node reverted the change by itself")
	require.NoError(t, os.Rename(filepath.Join(s.dir, "state.json"), filepath.Join(s.dir, "state.failed.json")))
	s.desire(t, nodeConfig(installerFrom, webImage, "two"))
	_, code = s.oneshot(t, "apply", "--stabilization-period", "10s")
	require.Zero(t, code, "the corrected configuration applies")
	s.serves(t, "two")
	assert.Equal(t, boot, s.bootID(t), "the node did not reboot")
}

func (s *suite) upgradeNeedsApproval(t *testing.T) {
	boot := s.bootID(t)
	s.desire(t, nodeConfig(s.installerTo, webImage, "two"))
	_, code := s.oneshot(t, "apply")
	require.Equal(t, exitAwaitingApproval, code)
	assert.Equal(t, boot, s.bootID(t), "nothing rebooted")
	assert.Equal(t, talosFrom, s.version(t))
	s.serves(t, "two")
}

func (s *suite) upgrade(t *testing.T) {
	boot := s.bootID(t)
	out, code := s.oneshot(t, "plan")
	require.Zero(t, code)
	line, _, _ := strings.Cut(out, "\n")
	_, digest, ok := strings.Cut(line, "digest ")
	require.True(t, ok, line)

	_, code = s.oneshot(t, "apply", "--approve", digest)
	require.Zero(t, code)
	assert.Equal(t, s.talosTo, s.version(t))
	assert.NotEqual(t, boot, s.bootID(t))
	s.serves(t, "two")
}

func (s *suite) liveChangeAfterUpgrade(t *testing.T) {
	s.live(t, nodeConfig(s.installerTo, webImage, "three"), "three")
}
