//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"strings"
)

// pullThroughUpstreams are the registries the nodes pull from: the installer
// from the Image Factory, the Kubernetes control plane, kube-proxy, CoreDNS,
// etcd and pause from registry.k8s.io, and the kubelet and flannel from
// ghcr.io. The test's own images come from the registry on the host.
var pullThroughUpstreams = []string{"factory.talos.dev", "registry.k8s.io", "ghcr.io"}

// cacheVolumePrefix names the Docker volumes that keep the cached images
// between runs. They are shared by every run and outlive make test-e2e-clean.
const cacheVolumePrefix = "talos-machineconfig-controller-e2e-cache-"

func (e *environment) cacheName(upstream string) string { return e.name + "-cache-" + upstream }

// startCaches starts a pull-through cache on the host for each upstream, so
// that the nodes need no route to the internet: the host fetches for them.
func (e *environment) startCaches(ctx context.Context) error {
	if !e.pullThrough {
		return nil
	}
	e.cachePorts = map[string]int{}
	for _, upstream := range pullThroughUpstreams {
		port, err := freePort()
		if err != nil {
			return err
		}
		volume := cacheVolumePrefix + upstream
		if _, err := command(ctx, nil, "docker", "volume", "create", "--label", e2eLabel, volume); err != nil {
			return err
		}
		name := e.cacheName(upstream)
		if _, err := command(ctx, nil, "docker", "run", "-d", "--name", name, "--label", e2eLabel,
			"-p", fmt.Sprintf("%d:5000", port),
			"-v", volume+":/var/lib/registry",
			"-e", "REGISTRY_PROXY_REMOTEURL=https://"+upstream,
			registryImage); err != nil {
			return err
		}
		e.containers = append(e.containers, name)
		e.cachePorts[upstream] = port
	}
	return nil
}

// pullThroughPatch returns the configuration documents that make a node boot
// without the internet: a mirror on the gateway for each upstream, by address
// so that no pull needs DNS, no time sync, and no discovery service.
func (e *environment) pullThroughPatch() string {
	var b strings.Builder
	for _, upstream := range pullThroughUpstreams {
		// The fallback to the upstream stays on: it is never tried while the
		// cache answers, and a node with internet survives a dead cache.
		fmt.Fprintf(&b, "---\napiVersion: v1alpha1\nkind: RegistryMirrorConfig\nname: %s\nendpoints:\n  - url: http://%s:%d\n",
			upstream, e.gateway, e.cachePorts[upstream])
	}
	// Talos otherwise holds the boot until time.cloudflare.com answers. A
	// QEMU VM takes its clock from the host's, and a container shares it.
	b.WriteString("---\napiVersion: v1alpha1\nkind: TimeSyncConfig\nenabled: false\n")
	// discovery.talos.dev is not needed to form the cluster, and failing to
	// reach it only fills the log.
	b.WriteString("---\napiVersion: v1alpha1\nkind: DiscoveryServiceConfig\nname: default\n$patch: delete\n")
	return b.String()
}
