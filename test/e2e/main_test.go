//go:build e2e

// Package e2e runs the controller against a disposable Talos cluster: it
// creates the cluster, adopts what the nodes run into a Flux artifact, installs
// the controller from a freshly built image, and drives it through rollouts.
// README.md describes the requirements and the scenarios.
package e2e

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/go-logr/logr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/containdk/talos-machineconfig-controller/pkg/machineconfig"
)

const (
	controllerNamespace = "talos-system"
	sourceNamespace     = "flux-system"
	sourceName          = "talos-machineconfig"
	objectName          = "e2e"
	artifactRoot        = "clusters/e2e/talos"
	imageRepository     = "talos-machineconfig-controller"
	imageTag            = "e2e"
	registryImage       = "registry:2.8.3"
	artifactImage       = "nginx:1.29-alpine"
	workloadImage       = "registry.k8s.io/pause:3.10"
)

// env is the environment every test runs in. TestMain builds it once.
var env *environment

type node struct {
	Name string // the Kubernetes Node name
	IP   string
	Role machineconfig.Role
}

type environment struct {
	prov    provisioner
	name    string
	subnet  netip.Prefix
	gateway string
	dir     string
	// ownDir is set when the test created dir, and removes it after a passing run.
	ownDir   bool
	repoRoot string
	keep     bool
	failed   bool

	talosconfig string
	kubeconfig  string

	registryPort int
	artifactPort int
	containers   []string

	nodes []node
	// adopted holds each node's configuration as the cluster created it, by node name.
	adopted map[string][]byte
	// talosSecrets is the secrets bundle recovered from the control plane's configuration.
	talosSecrets []byte

	kube     client.Client
	revision int
}

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	ctrllog.SetLogger(logr.Discard())
	e, err := setup(context.Background())
	if e != nil {
		defer e.teardown()
	}
	if err != nil {
		log.Printf("e2e setup failed: %v", err)
		if e != nil {
			e.failed = true
			e.dumpDiagnostics()
		}
		return 1
	}
	env = e
	code := m.Run()
	e.failed = code != 0
	e.dumpDiagnostics()
	return code
}

func setup(ctx context.Context) (*environment, error) {
	prov, err := newProvisioner(getenv("E2E_PROVISIONER", "docker"))
	if err != nil {
		return nil, err
	}
	subnet, err := netip.ParsePrefix(getenv("E2E_SUBNET", "10.66.0.0/24"))
	if err != nil {
		return nil, fmt.Errorf("E2E_SUBNET: %w", err)
	}
	root, err := repoRoot()
	if err != nil {
		return nil, err
	}
	dir := os.Getenv("E2E_WORKDIR")
	if dir == "" {
		dir, err = os.MkdirTemp("", "tmc-e2e-")
		if err == nil {
			err = chownToSudoUser(dir)
		}
	} else {
		err = os.MkdirAll(dir, 0o755)
	}
	if err != nil {
		return nil, err
	}
	// kustomize resolves symlinks, so the relative path from the overlay to
	// the repository breaks under macOS's /var -> /private/var unless both
	// sides are resolved.
	if dir, err = filepath.EvalSymlinks(dir); err != nil {
		return nil, err
	}
	if root, err = filepath.EvalSymlinks(root); err != nil {
		return nil, err
	}
	ownDir := os.Getenv("E2E_WORKDIR") == ""
	keep, _ := strconv.ParseBool(os.Getenv("E2E_KEEP"))

	e := &environment{
		prov:        prov,
		name:        getenv("E2E_CLUSTER_NAME", "tmc-e2e"),
		subnet:      subnet,
		gateway:     subnet.Masked().Addr().Next().String(),
		dir:         dir,
		ownDir:      ownDir,
		repoRoot:    root,
		keep:        keep,
		talosconfig: filepath.Join(dir, "talosconfig"),
		kubeconfig:  filepath.Join(dir, "kubeconfig"),
		adopted:     map[string][]byte{},
	}
	log.Printf("e2e: provisioner %s, cluster %s, work directory %s", prov.name(), e.name, dir)

	steps := []struct {
		name string
		fn   func(context.Context) error
	}{
		{"reserve ports", e.reservePorts},
		{"create the Talos cluster", e.createCluster},
		{"start the registry and the artifact server", e.startHelpers},
		{"build and push the controller image", e.pushImage},
		{"adopt the node configurations", e.adopt},
		{"install the controller", e.install},
	}
	for _, s := range steps {
		log.Printf("e2e: %s", s.name)
		if err := s.fn(ctx); err != nil {
			return e, fmt.Errorf("%s: %w", s.name, err)
		}
	}
	return e, nil
}

func (e *environment) teardown() {
	if e.keep {
		log.Printf("e2e: E2E_KEEP is set; the cluster and helpers stay up. Remove them with:\n"+
			"  talosctl cluster destroy --name %s --state %s\n  docker rm -f %s-registry %s-artifacts",
			e.name, e.stateDir(), e.name, e.name)
		return
	}
	if err := e.prov.destroy(context.Background(), e); err != nil {
		log.Printf("e2e: destroying the cluster: %v", err)
	}
	for _, c := range e.containers {
		if _, err := command(context.Background(), nil, "docker", "rm", "-f", c); err != nil {
			log.Printf("e2e: removing container %s: %v", c, err)
		}
	}
	// The directory holds the throwaway cluster's secrets; a failed run keeps
	// it for the diagnostics.
	if e.ownDir && !e.failed {
		if err := os.RemoveAll(e.dir); err != nil {
			log.Printf("e2e: removing %s: %v", e.dir, err)
		}
	}
}

func (e *environment) stateDir() string { return filepath.Join(e.dir, "state") }

func (e *environment) controlPlane() node {
	for _, n := range e.nodes {
		if n.Role == machineconfig.RoleControlPlane {
			return n
		}
	}
	return node{}
}

func (e *environment) workers() []node {
	var out []node
	for _, n := range e.nodes {
		if n.Role == machineconfig.RoleWorker {
			out = append(out, n)
		}
	}
	return out
}

func getenv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func repoRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("go.mod not found above the working directory")
		}
		dir = parent
	}
}

// chownToSudoUser gives a directory created under sudo to the user who ran
// sudo. Docker Desktop on macOS mounts the artifacts below it as that user,
// and cannot reach them in a directory only root may enter.
func chownToSudoUser(dir string) error {
	uid, err := strconv.Atoi(os.Getenv("SUDO_UID"))
	if err != nil {
		return nil
	}
	gid, err := strconv.Atoi(os.Getenv("SUDO_GID"))
	if err != nil {
		return nil
	}
	return os.Chown(dir, uid, gid)
}
