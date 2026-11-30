// Command compose writes the tokenized machine configuration of every node of
// one cluster from per-node Talos patches. It is one way to produce the layout
// docs/contract.md describes, and it needs no secret.
//
//	compose --input-dir <patches>/<cluster> \
//	        --output-dir <git>/clusters/<cluster>/talos \
//	        --cluster-name <name> --endpoint https://<vip>:6443 \
//	        --talos-version v1.14 --kubernetes-version 1.34.1
//
// Each input node directory holds node.yaml and the patch files, applied in
// file name order. Each output node directory receives machineconfig.yaml and
// a copy of node.yaml. Output node directories without an input are removed.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/containdk/talos-machineconfig-controller/pkg/machineconfig"
)

func main() {
	if err := run(os.Args[1:], os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "compose: %v\n", err)
		os.Exit(1)
	}
}

type options struct {
	inputDir, outputDir string
	clusterName         string
	endpoint            string
	talosVersion        string
	kubernetesVersion   string
}

func parseFlags(args []string, stderr io.Writer) (options, error) {
	var o options
	fs := flag.NewFlagSet("compose", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&o.inputDir, "input-dir", "", "the directory with one subdirectory of patches and node.yaml per node")
	fs.StringVar(&o.outputDir, "output-dir", "", "the directory to write one subdirectory per node to, as docs/contract.md describes")
	fs.StringVar(&o.clusterName, "cluster-name", "", "the cluster name")
	fs.StringVar(&o.endpoint, "endpoint", "", "the Kubernetes API endpoint, https://<vip>:6443")
	fs.StringVar(&o.talosVersion, "talos-version", "", "the Talos version contract, such as v1.14")
	fs.StringVar(&o.kubernetesVersion, "kubernetes-version", "", "the Kubernetes version")
	if err := fs.Parse(args); err != nil {
		return o, err
	}
	if fs.NArg() > 0 {
		return o, fmt.Errorf("unexpected arguments: %v", fs.Args())
	}
	var missing []string
	fs.VisitAll(func(f *flag.Flag) {
		if f.Value.String() == "" {
			missing = append(missing, "--"+f.Name)
		}
	})
	if len(missing) > 0 {
		return o, fmt.Errorf("missing %s", strings.Join(missing, ", "))
	}
	return o, nil
}

// composed is one node's output, held in memory until every node has composed,
// so a failure leaves the output directory as it was.
type composed struct {
	name          string
	machineConfig []byte
	nodeYAML      []byte
}

func run(args []string, stderr io.Writer) error {
	o, err := parseFlags(args, stderr)
	if err != nil {
		return err
	}
	log := slog.New(slog.NewTextHandler(stderr, nil))

	nodes, err := composeAll(o)
	if err != nil {
		return err
	}
	if err := write(o.outputDir, nodes); err != nil {
		return err
	}
	for _, n := range nodes {
		log.Info("composed machine configuration", "node", n.name, "path", filepath.Join(o.outputDir, n.name, machineconfig.MachineConfigFile))
	}
	return nil
}

func composeAll(o options) ([]composed, error) {
	entries, err := os.ReadDir(o.inputDir)
	if err != nil {
		return nil, fmt.Errorf("reading the input directory: %w", err)
	}
	var out []composed
	byAddress := map[string]string{}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		c, address, err := composeNode(o, e.Name())
		if err != nil {
			return nil, fmt.Errorf("node %s: %w", e.Name(), err)
		}
		if other, dup := byAddress[address]; dup {
			return nil, fmt.Errorf("nodes %s and %s share address %s", other, c.name, address)
		}
		byAddress[address] = c.name
		out = append(out, c)
	}
	return out, nil
}

func composeNode(o options, name string) (composed, string, error) {
	dir := filepath.Join(o.inputDir, name)
	nodeYAML, err := os.ReadFile(filepath.Join(dir, machineconfig.NodeFile)) // #nosec G304 -- a file under the input directory
	if err != nil {
		return composed{}, "", fmt.Errorf("reading %s: %w", machineconfig.NodeFile, err)
	}
	node, err := machineconfig.ParseNode(nodeYAML)
	if err != nil {
		return composed{}, "", err
	}
	if node.Name != name {
		return composed{}, "", fmt.Errorf("%s names node %q, not the directory's name", machineconfig.NodeFile, node.Name)
	}

	patches, err := readPatches(dir)
	if err != nil {
		return composed{}, "", err
	}
	cfg, err := machineconfig.Compose(machineconfig.ComposeOptions{
		ClusterName:       o.clusterName,
		Endpoint:          o.endpoint,
		Role:              node.Role,
		TalosVersion:      o.talosVersion,
		KubernetesVersion: o.kubernetesVersion,
		SecretsBundle:     machineconfig.PlaceholderSecrets(),
		Patches:           patches,
	})
	if err != nil {
		return composed{}, "", err
	}
	tokenized, err := machineconfig.Tokenize(cfg)
	if err != nil {
		return composed{}, "", err
	}
	return composed{name: name, machineConfig: tokenized, nodeYAML: nodeYAML}, node.Address, nil
}

// readPatches returns a node's patch files in file name order, the order
// `talosctl gen config --config-patch` applies a list of patches in.
func readPatches(dir string) ([][]byte, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("reading patches: %w", err)
	}
	var names []string
	for _, e := range entries {
		if e.Type().IsRegular() && strings.HasSuffix(e.Name(), ".yaml") && e.Name() != machineconfig.NodeFile {
			names = append(names, e.Name())
		}
	}
	slices.Sort(names)
	if len(names) == 0 {
		return nil, errors.New("no patch files")
	}
	patches := make([][]byte, 0, len(names))
	for _, n := range names {
		b, err := os.ReadFile(filepath.Join(dir, n)) // #nosec G304 -- a file under the input directory
		if err != nil {
			return nil, fmt.Errorf("reading patch %s: %w", n, err)
		}
		patches = append(patches, b)
	}
	return patches, nil
}

func write(outputDir string, nodes []composed) error {
	if err := os.MkdirAll(outputDir, 0o750); err != nil {
		return fmt.Errorf("creating the output directory: %w", err)
	}
	keep := map[string]bool{}
	for _, n := range nodes {
		keep[n.name] = true
		dir := filepath.Join(outputDir, n.name)
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return fmt.Errorf("creating %s: %w", dir, err)
		}
		if err := writeFile(filepath.Join(dir, machineconfig.MachineConfigFile), n.machineConfig); err != nil {
			return err
		}
		if err := writeFile(filepath.Join(dir, machineconfig.NodeFile), n.nodeYAML); err != nil {
			return err
		}
	}

	entries, err := os.ReadDir(outputDir)
	if err != nil {
		return fmt.Errorf("reading the output directory: %w", err)
	}
	for _, e := range entries {
		if e.IsDir() && !keep[e.Name()] {
			if err := os.RemoveAll(filepath.Join(outputDir, e.Name())); err != nil {
				return fmt.Errorf("removing node %s: %w", e.Name(), err)
			}
		}
	}
	return nil
}

// writeFile replaces path through a rename, so a reader never sees half a file.
func writeFile(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".compose-*")
	if err != nil {
		return fmt.Errorf("writing %s: %w", path, err)
	}
	_, werr := tmp.Write(data)
	cerr := tmp.Close()
	if err := errors.Join(werr, cerr); err != nil {
		_ = os.Remove(tmp.Name())
		return fmt.Errorf("writing %s: %w", path, err)
	}
	// The content is tokenized and goes to Git, so it is world-readable like any checkout.
	if err := os.Chmod(tmp.Name(), 0o644); err != nil { // #nosec G302
		_ = os.Remove(tmp.Name())
		return fmt.Errorf("writing %s: %w", path, err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		_ = os.Remove(tmp.Name())
		return fmt.Errorf("writing %s: %w", path, err)
	}
	return nil
}
