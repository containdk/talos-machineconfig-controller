package machineconfig

import (
	"errors"
	"regexp"

	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"go.yaml.in/yaml/v4"
)

var (
	versionTag = regexp.MustCompile(`:v(\d+\.\d+\.\d+)`)
	// A node reports a Talos pre-release with its suffix, so the suffix is
	// part of the version, unlike a site build suffix.
	talosTag = regexp.MustCompile(`:(v\d+\.\d+\.\d+(?:-(?:alpha|beta|rc)\.\d+)?)`)
	// The loader quotes offending values, and a resolved configuration holds secrets.
	errLoad = errors.New("the machine configuration does not load")
)

// TalosVersion returns the Talos version a resolved configuration was composed
// for, read from the tag of its installer image, see InstallerImage. It
// returns "" when the image names no version. The version is the leading
// vX.Y.Z of the tag with an alpha, beta or rc suffix as Talos tags its
// pre-releases, so v1.15.0-rc.0 stays as it is and a site build suffix such
// as v1.13.5-1 gives v1.13.5.
func TalosVersion(resolved []byte) (string, error) {
	image, err := InstallerImage(resolved)
	if err != nil {
		return "", err
	}
	if m := talosTag.FindStringSubmatch(image); m != nil {
		return m[1], nil
	}
	return "", nil
}

// InstallerImage returns the installer image a resolved configuration names:
// machine.install.image in the v1alpha1 document when its tag names a
// version, else installer.image of an UnattendedInstallConfig document. It
// returns "" when neither names a versioned image.
func InstallerImage(resolved []byte) (string, error) {
	cfg, err := configloader.NewFromBytes(resolved)
	if err != nil {
		return "", errLoad
	}
	if m := cfg.Machine(); m != nil && m.Install() != nil {
		if image := m.Install().Image(); versionOf(image) != "" {
			return image, nil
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
		if image := scalarAt(doc, "installer", "image"); versionOf(image) != "" {
			return image, nil
		}
	}
	return "", nil
}

// KubernetesVersions are the Kubernetes versions a configuration names for
// each component, read from the tags of the component images. A component
// whose image the configuration does not name, or whose tag carries no
// version, is "".
type KubernetesVersions struct {
	Kubelet           string
	APIServer         string
	ControllerManager string
	Scheduler         string
}

// kubernetesImages lists where Talos 1.14 takes each component's image from:
// the v1alpha1 document or the component's own document. Talos refuses a
// configuration that sets both.
var kubernetesImages = []struct {
	v1alpha1 []string
	kind     string
	field    func(*KubernetesVersions) *string
}{
	{[]string{"machine", "kubelet", "image"}, "KubeletConfig", func(v *KubernetesVersions) *string { return &v.Kubelet }},
	{[]string{"cluster", "apiServer", "image"}, "KubeAPIServerConfig", func(v *KubernetesVersions) *string { return &v.APIServer }},
	{[]string{"cluster", "controllerManager", "image"}, "KubeControllerManagerConfig", func(v *KubernetesVersions) *string { return &v.ControllerManager }},
	{[]string{"cluster", "scheduler", "image"}, "KubeSchedulerConfig", func(v *KubernetesVersions) *string { return &v.Scheduler }},
}

// ReadKubernetesVersions returns the Kubernetes versions a resolved
// configuration names, each the leading vX.Y.Z of its image tag.
func ReadKubernetesVersions(resolved []byte) (KubernetesVersions, error) {
	// The documents are read as written. The typed accessors fill in Talos's
	// default image for a component without one, which would report a
	// version nobody chose in Git.
	docs, err := decodeDocs(resolved)
	if err != nil {
		return KubernetesVersions{}, errLoad
	}
	var out KubernetesVersions
	for _, doc := range docs {
		kind := scalarAt(doc, "kind")
		for _, img := range kubernetesImages {
			f := img.field(&out)
			switch {
			case *f != "":
			case kind == img.kind:
				*f = versionOf(scalarAt(doc, "image"))
			case kind == "" && scalarAt(doc, "version") == "v1alpha1":
				*f = versionOf(scalarAt(doc, img.v1alpha1...))
			}
		}
	}
	return out, nil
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
