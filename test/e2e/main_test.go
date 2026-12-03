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
	"strings"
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
	// e2eLabel marks the containers and volumes a run creates, which
	// make test-e2e-clean finds by it.
	e2eLabel = "talos-machineconfig-controller.e2e=true"
)

// env is the environment every test runs in. TestMain builds it once.
var env *environment

type node struct {
	Name string // the Kubernetes Node name
	IP   string
	Role machineconfig.Role
}

type environment struct {
	prov provisioner
	name string
	// controlPlanes is the number of control planes, 1 or 3. With three, the
	// controller runs two replicas and the cluster starts on kubernetesFrom.
	controlPlanes  int
	kubernetesFrom string
	subnet         netip.Prefix
	gateway        string
	dir            string
	// ownDir is set when the test created dir, and removes it after a passing run.
	ownDir   bool
	repoRoot string
	keep     bool
	failed   bool

	talosconfig string
	kubeconfig  string

	registryPort int
	artifactPort int
	// pullThrough routes the nodes' image pulls through caches on the host,
	// by upstream registry in cachePorts.
	pullThrough bool
	cachePorts  map[string]int
	containers  []string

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
	pullThrough, _ := strconv.ParseBool(os.Getenv("E2E_PULL_THROUGH"))
	controlPlanes, err := strconv.Atoi(getenv("E2E_CONTROL_PLANES", "1"))
	if err != nil || (controlPlanes != 1 && controlPlanes != 3) {
		return nil, fmt.Errorf("E2E_CONTROL_PLANES %q is neither 1 nor 3", os.Getenv("E2E_CONTROL_PLANES"))
	}
	// The three-control-plane scenarios reboot and upgrade nodes, which
	// Talos in a container cannot.
	if controlPlanes > 1 && !prov.canReboot() {
		return nil, fmt.Errorf("E2E_CONTROL_PLANES=%d needs a provisioner that can reboot nodes, such as qemu", controlPlanes)
	}

	e := &environment{
		prov:           prov,
		name:           getenv("E2E_CLUSTER_NAME", "tmc-e2e"),
		controlPlanes:  controlPlanes,
		kubernetesFrom: getenv("E2E_KUBERNETES_FROM", "1.36.7"),
		subnet:         subnet,
		gateway:        subnet.Masked().Addr().Next().String(),
		dir:            dir,
		ownDir:         ownDir,
		repoRoot:       root,
		keep:           keep,
		pullThrough:    pullThrough,
		talosconfig:    filepath.Join(dir, "talosconfig"),
		kubeconfig:     filepath.Join(dir, "kubeconfig"),
		adopted:        map[string][]byte{},
	}
	log.Printf("e2e: provisioner %s, cluster %s, %d control planes, pull-through caches %t, work directory %s",
		prov.name(), e.name, controlPlanes, pullThrough, dir)

	steps := []struct {
		name string
		fn   func(context.Context) error
	}{
		{"reserve ports", e.reservePorts},
		{"start the pull-through caches", e.startCaches},
		{"create the Talos cluster", e.createCluster},
		{"start the registry and the artifact server", e.startHelpers},
		{"build and push the controller image", e.pushImage},
		{"build and push the API block image", e.pushAPIBlockImage},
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
			"  talosctl cluster destroy --name %s --state %s\n  docker rm -f %s",
			e.name, e.stateDir(), strings.Join(e.containers, " "))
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

func (e *environment) controlPlaneNodes() []node {
	var out []node
	for _, n := range e.nodes {
		if n.Role == machineconfig.RoleControlPlane {
			out = append(out, n)
		}
	}
	return out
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
