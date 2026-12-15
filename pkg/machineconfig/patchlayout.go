package machineconfig

import (
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strings"

	"sigs.k8s.io/yaml"
)

// ClusterFile marks the patch layout. With it, a cluster's directory holds
// patches instead of composed configuration:
//
//	<path>/cluster.yaml
//	<path>/<node>/node.yaml
//	<path>/<node>/<patch>.yaml   applied in file name order
//
// LoadDir composes each node from its patches, as `compose` does, so the
// controller can read what a renderer writes without a composing step in
// between.
const ClusterFile = "cluster.yaml"

// Cluster is the content of cluster.yaml: the inputs of composition that are
// the same for every node.
type Cluster struct {
	// Name is the cluster name.
	Name string `json:"name"`
	// Endpoint is the Kubernetes API endpoint, https://<vip>:6443.
	Endpoint string `json:"endpoint"`
	// TalosVersion is the Talos version contract, such as v1.14.
	TalosVersion string `json:"talosVersion"`
	// KubernetesVersion is the Kubernetes version the base configuration is
	// generated for.
	KubernetesVersion string `json:"kubernetesVersion"`
}

// ParseCluster parses and checks cluster.yaml.
func ParseCluster(b []byte) (Cluster, error) {
	var c Cluster
	if err := yaml.UnmarshalStrict(b, &c); err != nil {
		return Cluster{}, fmt.Errorf("parsing %s: %w", ClusterFile, err)
	}
	var errs []error
	for field, v := range map[string]string{
		"name": c.Name, "endpoint": c.Endpoint, "talosVersion": c.TalosVersion, "kubernetesVersion": c.KubernetesVersion,
	} {
		if strings.TrimSpace(v) == "" {
			errs = append(errs, fmt.Errorf("%s is empty", field))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return Cluster{}, fmt.Errorf("%s: %w", ClusterFile, err)
	}
	return c, nil
}

// ReadPatches returns the patch files of a node directory in file name order,
// the order `talosctl gen config --config-patch` applies a list of patches
// in. Every regular *.yaml file other than node.yaml is a patch.
func ReadPatches(fsys fs.FS, dir string) ([][]byte, error) {
	entries, err := fs.ReadDir(fsys, dir)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", dir, err)
	}
	var names []string
	for _, e := range entries {
		if e.Type().IsRegular() && strings.HasSuffix(e.Name(), ".yaml") && e.Name() != NodeFile {
			names = append(names, e.Name())
		}
	}
	slices.Sort(names)
	if len(names) == 0 {
		return nil, fmt.Errorf("no patch files in %s", dir)
	}
	patches := make([][]byte, 0, len(names))
	for _, n := range names {
		b, err := fs.ReadFile(fsys, path.Join(dir, n))
		if err != nil {
			return nil, fmt.Errorf("reading patch %s: %w", path.Join(dir, n), err)
		}
		patches = append(patches, b)
	}
	return patches, nil
}

// ComposeNode composes the tokenized configuration of one node of the patch
// layout from the placeholder bundle, so it needs no secret.
func ComposeNode(c Cluster, n Node, patches [][]byte) ([]byte, error) {
	cfg, err := Compose(ComposeOptions{
		ClusterName:       c.Name,
		Endpoint:          c.Endpoint,
		Role:              n.Role,
		TalosVersion:      c.TalosVersion,
		KubernetesVersion: c.KubernetesVersion,
		SecretsBundle:     PlaceholderSecrets(),
		Patches:           patches,
	})
	if err != nil {
		return nil, err
	}
	return Tokenize(cfg)
}

// loadPatchLayout composes every <dir>/<node>/ with a node.yaml. A node
// directory that also holds machineconfig.yaml is refused: it is not clear
// which of the two applies.
func loadPatchLayout(fsys fs.FS, dir string, clusterYAML []byte) ([]NodeConfig, error) {
	c, err := ParseCluster(clusterYAML)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", dir, err)
	}
	entries, err := fs.ReadDir(fsys, dir)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", dir, err)
	}
	var nodes []NodeConfig
	byAddress := map[string]string{}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		nodeDir := path.Join(dir, e.Name())
		meta, err := fs.ReadFile(fsys, path.Join(nodeDir, NodeFile))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return nil, fmt.Errorf("reading %s: %w", path.Join(nodeDir, NodeFile), err)
		}
		if _, err := fs.Stat(fsys, path.Join(nodeDir, MachineConfigFile)); err == nil {
			return nil, fmt.Errorf("%s has %s beside %s; a directory with %s holds patches only", nodeDir, MachineConfigFile, NodeFile, ClusterFile)
		}
		n, err := ParseNode(meta)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", nodeDir, err)
		}
		if n.Name != e.Name() {
			return nil, fmt.Errorf("%s: %s names node %q, not the directory's name", nodeDir, NodeFile, n.Name)
		}
		if other, dup := byAddress[n.Address]; dup {
			return nil, fmt.Errorf("nodes %q and %q share address %s", other, n.Name, n.Address)
		}
		byAddress[n.Address] = n.Name
		patches, err := ReadPatches(fsys, nodeDir)
		if err != nil {
			return nil, err
		}
		tokenized, err := ComposeNode(c, n, patches)
		if err != nil {
			return nil, fmt.Errorf("%s: composing: %w", nodeDir, err)
		}
		nodes = append(nodes, NodeConfig{Node: n, Tokenized: tokenized})
	}
	slices.SortFunc(nodes, func(a, b NodeConfig) int { return strings.Compare(a.Node.Name, b.Node.Name) })
	return nodes, nil
}
