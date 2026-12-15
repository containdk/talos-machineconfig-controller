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

// ParseNode parses and checks node.yaml.
func ParseNode(b []byte) (Node, error) {
	var n Node
	if err := yaml.UnmarshalStrict(b, &n); err != nil {
		return Node{}, fmt.Errorf("parsing %s: %w", NodeFile, err)
	}
	var errs []error
	if n.Name == "" {
		errs = append(errs, errors.New("name is empty"))
	}
	if n.Role != RoleControlPlane && n.Role != RoleWorker {
		errs = append(errs, fmt.Errorf("unknown role %q", n.Role))
	}
	if strings.TrimSpace(n.Address) == "" {
		errs = append(errs, errors.New("address is empty"))
	}
	if err := errors.Join(errs...); err != nil {
		return Node{}, fmt.Errorf("%s: %w", NodeFile, err)
	}
	return n, nil
}

// LoadDir reads every <dir>/<node>/ with a machineconfig.yaml and node.yaml from fsys.
// It fails on a directory with only one of the two files, on a node.yaml whose
// name differs from its directory, on an invalid node.yaml, and on duplicate
// addresses. A directory with neither file is not a node and is skipped. The
// result is sorted by name.
//
// When <dir>/cluster.yaml exists, the directory has the patch layout instead,
// see ClusterFile: each node is composed from its patches and tokenized, and
// the result is the same as for the composed layout.
func LoadDir(fsys fs.FS, dir string) ([]NodeConfig, error) {
	clusterYAML, err := fs.ReadFile(fsys, path.Join(dir, ClusterFile))
	switch {
	case err == nil:
		return loadPatchLayout(fsys, dir, clusterYAML)
	case !errors.Is(err, fs.ErrNotExist):
		return nil, fmt.Errorf("reading %s: %w", path.Join(dir, ClusterFile), err)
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
		cfg, cfgErr := fs.ReadFile(fsys, path.Join(nodeDir, MachineConfigFile))
		meta, metaErr := fs.ReadFile(fsys, path.Join(nodeDir, NodeFile))
		cfgMissing, metaMissing := errors.Is(cfgErr, fs.ErrNotExist), errors.Is(metaErr, fs.ErrNotExist)
		switch {
		case cfgMissing && metaMissing:
			continue
		case cfgMissing:
			return nil, fmt.Errorf("%s has %s but no %s", nodeDir, NodeFile, MachineConfigFile)
		case metaMissing:
			return nil, fmt.Errorf("%s has %s but no %s", nodeDir, MachineConfigFile, NodeFile)
		case cfgErr != nil:
			return nil, fmt.Errorf("reading %s: %w", path.Join(nodeDir, MachineConfigFile), cfgErr)
		case metaErr != nil:
			return nil, fmt.Errorf("reading %s: %w", path.Join(nodeDir, NodeFile), metaErr)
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
		nodes = append(nodes, NodeConfig{Node: n, Tokenized: cfg})
	}
	slices.SortFunc(nodes, func(a, b NodeConfig) int { return strings.Compare(a.Node.Name, b.Node.Name) })
	return nodes, nil
}
