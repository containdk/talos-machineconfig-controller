//go:build e2e

package e2e

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/containdk/talos-machineconfig-controller/pkg/machineconfig"
)

// provisioner creates and destroys a Talos cluster with talosctl.
type provisioner interface {
	name() string
	// canReboot reports whether nodes can be rebooted. Talos in a container
	// refuses a reboot and has no boot ID, so the controller cannot commit a
	// try or reboot there.
	canReboot() bool
	createArgs(e *environment) []string
	destroy(ctx context.Context, e *environment) error
}

func newProvisioner(name string) (provisioner, error) {
	switch name {
	case "docker":
		return dockerProvisioner{}, nil
	case "qemu":
		// QEMU networking needs root on Linux and macOS alike.
		if os.Geteuid() != 0 {
			return nil, errors.New("the qemu provisioner needs root: run sudo -E make test-e2e E2E_PROVISIONER=qemu")
		}
		return qemuProvisioner{}, nil
	default:
		return nil, fmt.Errorf("E2E_PROVISIONER %q is neither docker nor qemu", name)
	}
}

type dockerProvisioner struct{}

func (dockerProvisioner) name() string    { return "docker" }
func (dockerProvisioner) canReboot() bool { return false }

func (dockerProvisioner) createArgs(e *environment) []string {
	return []string{"cluster", "create", "docker", "--subnet", e.subnet.String()}
}

func (dockerProvisioner) destroy(ctx context.Context, e *environment) error {
	_, err := command(ctx, nil, "talosctl", "cluster", "destroy", "--name", e.name, "--state", e.stateDir())
	return err
}

type qemuProvisioner struct{}

func (qemuProvisioner) name() string    { return "qemu" }
func (qemuProvisioner) canReboot() bool { return true }

func (qemuProvisioner) createArgs(e *environment) []string {
	return []string{"cluster", "create", "qemu", "--cidr", e.subnet.String(), "--disks", "virtio:10GiB"}
}

func (qemuProvisioner) destroy(ctx context.Context, e *environment) error {
	_, err := command(ctx, nil, "talosctl", "cluster", "destroy", "--name", e.name, "--state", e.stateDir(), "--force")
	return err
}

func (e *environment) reservePorts(context.Context) error {
	var err error
	if e.registryPort, err = freePort(); err != nil {
		return err
	}
	e.artifactPort, err = freePort()
	return err
}

// registryHost is where the nodes pull the controller image from.
func (e *environment) registryHost() string {
	return fmt.Sprintf("%s:%d", e.gateway, e.registryPort)
}

func (e *environment) createCluster(ctx context.Context) error {
	// Plain HTTP: the registry is a throwaway container on the host.
	patch := fmt.Sprintf(`apiVersion: v1alpha1
kind: RegistryMirrorConfig
name: %[1]s
endpoints:
  - url: http://%[1]s
`, e.registryHost())
	if e.pullThrough {
		patch += e.pullThroughPatch()
	}
	// talosctl points the nodes at a DNS forwarder on the gateway, which does
	// not answer on some workstations, such as macOS behind a local DNS proxy;
	// the nodes then cannot pull their installer and never bootstrap.
	if ns := os.Getenv("E2E_NAMESERVERS"); ns != "" {
		patch += "---\napiVersion: v1alpha1\nkind: ResolverConfig\nnameservers:\n"
		for _, addr := range strings.Split(ns, ",") {
			patch += "  - address: " + strings.TrimSpace(addr) + "\n"
		}
	}
	patchFile := filepath.Join(e.dir, "registry-mirror.yaml")
	if err := os.WriteFile(patchFile, []byte(patch), 0o600); err != nil {
		return err
	}

	// One control plane runs the controller beside two workers to reboot.
	// Three keep etcd quorum through a control plane's reboot; one worker is
	// enough to drain before them, and each extra node costs 2 GiB.
	workers := "2"
	if e.controlPlanes > 1 {
		workers = "1"
	}
	args := append(e.prov.createArgs(e),
		"--name", e.name,
		"--state", e.stateDir(),
		"--talosconfig-destination", e.talosconfig,
		"--workers", workers,
		"--config-patch", "@"+patchFile,
	)
	// talosctl cluster create docker has no --controlplanes; only QEMU runs three.
	if e.controlPlanes > 1 {
		args = append(args, "--controlplanes", strconv.Itoa(e.controlPlanes), "--kubernetes-version", e.kubernetesFrom)
	}
	// talosctl merges the new cluster into $KUBECONFIG and switches its
	// current context; keep it out of the user's own kubeconfig.
	envs := []string{"KUBECONFIG=" + filepath.Join(e.dir, "talosctl-kubeconfig")}
	// talosctl writes controlplane.yaml and worker.yaml, with the cluster's
	// secrets, into its working directory; keep them out of the source tree.
	if _, err := commandIn(ctx, e.dir, envs, "talosctl", args...); err != nil {
		return err
	}

	show, err := command(ctx, nil, "talosctl", "cluster", "show", "--provisioner", e.prov.name(), "--name", e.name, "--state", e.stateDir())
	if err != nil {
		return err
	}
	info, err := parseClusterShow(show)
	if err != nil {
		return err
	}
	if info.gateway != "" && info.gateway != e.gateway {
		return fmt.Errorf("cluster network gateway is %s, expected %s", info.gateway, e.gateway)
	}

	cp := ""
	for _, n := range info.nodes {
		if n.Role == machineconfig.RoleControlPlane {
			cp = n.IP
		}
	}
	if cp == "" {
		return errors.New("talosctl cluster show lists no control plane")
	}
	if _, err := e.talosctl(ctx, "-n", cp, "kubeconfig", e.kubeconfig, "--force"); err != nil {
		return err
	}
	// The kubeconfig names the node address, which a Docker Desktop host
	// cannot route to; the endpoint cluster show reports is reachable.
	if info.endpoint != "" {
		b, err := os.ReadFile(e.kubeconfig)
		if err != nil {
			return err
		}
		b = []byte(strings.ReplaceAll(string(b), "https://"+cp+":6443", info.endpoint))
		if err := os.WriteFile(e.kubeconfig, b, 0o600); err != nil {
			return err
		}
	}
	if e.kube, err = newKubeClient(e.kubeconfig); err != nil {
		return err
	}
	e.nodes, err = e.nameNodes(ctx, info.nodes)
	return err
}

type clusterInfo struct {
	gateway  string
	endpoint string
	nodes    []node // names are talosctl's machine names, not Node names
}

// parseClusterShow reads the output of talosctl cluster show.
func parseClusterShow(out string) (clusterInfo, error) {
	var info clusterInfo
	inNodes := false
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		fields := strings.Fields(line)
		switch {
		case strings.HasPrefix(line, "NETWORK GATEWAY"):
			info.gateway = fields[len(fields)-1]
		case strings.HasPrefix(line, "KUBERNETES ENDPOINT"):
			info.endpoint = fields[len(fields)-1]
		case line == "NODES:":
			inNodes = true
		case inNodes && len(fields) >= 3 && fields[0] != "NAME":
			role := machineconfig.Role(fields[1])
			if role != machineconfig.RoleControlPlane && role != machineconfig.RoleWorker {
				continue
			}
			info.nodes = append(info.nodes, node{Name: strings.TrimPrefix(fields[0], "/"), Role: role, IP: fields[2]})
		}
	}
	if len(info.nodes) == 0 {
		return info, fmt.Errorf("no nodes in talosctl cluster show output:\n%s", out)
	}
	return info, sc.Err()
}

func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}
