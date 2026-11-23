package machineconfig

import (
	"errors"
	"regexp"

	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"go.yaml.in/yaml/v4"
)

var (
	versionTag = regexp.MustCompile(`:v(\d+\.\d+\.\d+)`)
	// The loader quotes offending values, and a resolved configuration holds secrets.
	errLoad = errors.New("the machine configuration does not load")
)

// TalosVersion returns the Talos version a resolved configuration was composed
// for, read from the tag of its installer image: machine.install.image in the
// v1alpha1 document, else installer.image of an UnattendedInstallConfig
// document. It returns "" when neither names a version. The version is the
// leading vX.Y.Z of the tag, so a site build suffix such as v1.13.5-1 gives
// v1.13.5.
func TalosVersion(resolved []byte) (string, error) {
	cfg, err := configloader.NewFromBytes(resolved)
	if err != nil {
		return "", errLoad
	}
	if m := cfg.Machine(); m != nil && m.Install() != nil {
		if v := versionOf(m.Install().Image()); v != "" {
			return v, nil
		}
	}
	docs, err := decodeDocs(resolved)
	if err != nil {
		return "", errLoad
	}
	for _, doc := range docs {
		if scalarAt(doc, "kind") != "UnattendedInstallConfig" {
			continue
		}
		if v := versionOf(scalarAt(doc, "installer", "image")); v != "" {
			return v, nil
		}
	}
	return "", nil
}

func versionOf(image string) string {
	m := versionTag.FindStringSubmatch(image)
	if m == nil {
		return ""
	}
	return "v" + m[1]
}

// scalarAt returns the scalar at a key path in a mapping node, or "".
func scalarAt(n *yaml.Node, path ...string) string {
	if n != nil && n.Kind == yaml.DocumentNode && len(n.Content) > 0 {
		n = n.Content[0]
	}
	for _, key := range path {
		if n == nil || n.Kind != yaml.MappingNode {
			return ""
		}
		var next *yaml.Node
		for i := 0; i+1 < len(n.Content); i += 2 {
			if n.Content[i].Value == key {
				next = n.Content[i+1]
				break
			}
		}
		n = next
	}
	if n == nil || n.Kind != yaml.ScalarNode {
		return ""
	}
	return n.Value
}
