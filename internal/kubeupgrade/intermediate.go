// Package kubeupgrade builds the intermediate machine configurations of a
// Kubernetes upgrade: what a node runs, with only some component images moved
// to the ones the desired configuration names.
package kubeupgrade

import (
	"bytes"
	"errors"
	"fmt"
	"io"

	"go.yaml.in/yaml/v4"

	"github.com/containdk/talos-machineconfig-controller/internal/rollout"
)

// ErrParse reports a configuration that does not parse. The YAML error is
// dropped: it can quote the offending value, and a resolved configuration
// holds secrets.
var ErrParse = errors.New("cannot parse machine configuration")

// ErrNoPlace reports a component whose image the desired configuration names
// in a document the node's configuration does not have. Adding the document
// could conflict with the v1alpha1 fields the node sets for the component.
var ErrNoPlace = errors.New("the node's configuration has no document to set the image in")

const v1alpha1Version = "v1alpha1"

// imagePlace is where Talos 1.14 reads a component's image from: a path in
// the v1alpha1 document, or the image field of the component's own document.
type imagePlace struct {
	path []string
	kind string
}

var places = map[string]imagePlace{
	rollout.ComponentKubelet:           {path: []string{"machine", "kubelet", "image"}, kind: "KubeletConfig"},
	rollout.ComponentAPIServer:         {path: []string{"cluster", "apiServer", "image"}, kind: "KubeAPIServerConfig"},
	rollout.ComponentControllerManager: {path: []string{"cluster", "controllerManager", "image"}, kind: "KubeControllerManagerConfig"},
	rollout.ComponentScheduler:         {path: []string{"cluster", "scheduler", "image"}, kind: "KubeSchedulerConfig"},
}

// Intermediate returns the active configuration with the image of each named
// component set to the one the desired configuration names. Everything else
// stays as the node runs it, so the only change a step makes is the component
// images, which Talos applies live. A component the desired configuration
// names no image for is left alone. The image is set where the active
// configuration names it, else where the desired one does.
//
// Errors never quote configuration content.
func Intermediate(active, desired []byte, components []string) ([]byte, error) {
	have, err := decode(active)
	if err != nil {
		return nil, err
	}
	want, err := decode(desired)
	if err != nil {
		return nil, err
	}
	for _, c := range components {
		p, ok := places[c]
		if !ok {
			return nil, fmt.Errorf("unknown Kubernetes component %q", c)
		}
		image, wantDoc := find(want, p)
		if image == nil {
			continue
		}
		if node, _ := find(have, p); node != nil {
			node.Value, node.Tag, node.Style = image.Value, image.Tag, image.Style
			continue
		}
		if err := place(have, p, wantDoc, image); err != nil {
			return nil, fmt.Errorf("%s: %w", c, err)
		}
	}
	return encode(have)
}

// find returns the scalar holding a component's image and whether it was in
// the component's own document, or nil.
func find(docs []*yaml.Node, p imagePlace) (*yaml.Node, bool) {
	for _, d := range docs {
		switch {
		case kindOf(d) == p.kind:
			if n := lookup(d, "image"); n != nil {
				return n, true
			}
		case isV1alpha1(d):
			if n := lookup(d, p.path...); n != nil {
				return n, false
			}
		}
	}
	return nil, false
}

// place sets an image the active configuration does not name.
func place(docs []*yaml.Node, p imagePlace, inOwnDoc bool, image *yaml.Node) error {
	for _, d := range docs {
		switch {
		case inOwnDoc && kindOf(d) == p.kind:
			set(d, []string{"image"}, image)
			return nil
		case !inOwnDoc && isV1alpha1(d):
			set(d, p.path, image)
			return nil
		}
	}
	return ErrNoPlace
}

func kindOf(d *yaml.Node) string {
	if n := lookup(d, "kind"); n != nil {
		return n.Value
	}
	return ""
}

func isV1alpha1(d *yaml.Node) bool {
	n := lookup(d, "version")
	return kindOf(d) == "" && n != nil && n.Value == v1alpha1Version
}

// lookup returns the scalar at a key path in a mapping, or nil.
func lookup(n *yaml.Node, path ...string) *yaml.Node {
	for _, key := range path {
		n = child(n, key)
	}
	if n == nil || n.Kind != yaml.ScalarNode {
		return nil
	}
	return n
}

func child(n *yaml.Node, key string) *yaml.Node {
	if n == nil || n.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == key {
			return n.Content[i+1]
		}
	}
	return nil
}

// set writes a copy of value at a key path, creating the mappings on the way.
// A key that holds something other than a mapping on the way is replaced.
func set(n *yaml.Node, path []string, value *yaml.Node) {
	for i, key := range path {
		next := child(n, key)
		last := i == len(path)-1
		switch {
		case last && next != nil:
			*next = *value
		case last:
			v := *value
			n.Content = append(n.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, &v)
		case next == nil || next.Kind != yaml.MappingNode:
			m := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
			if next != nil {
				*next = *m
				m = next
			} else {
				n.Content = append(n.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, m)
			}
			n = m
		default:
			n = next
		}
	}
}

func decode(b []byte) ([]*yaml.Node, error) {
	dec := yaml.NewDecoder(bytes.NewReader(b))
	var docs []*yaml.Node
	for {
		var doc yaml.Node
		err := dec.Decode(&doc)
		if errors.Is(err, io.EOF) {
			return docs, nil
		}
		if err != nil {
			return nil, ErrParse
		}
		if doc.Kind == yaml.DocumentNode && len(doc.Content) == 1 {
			docs = append(docs, doc.Content[0])
		}
	}
}

func encode(docs []*yaml.Node) ([]byte, error) {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(4)
	for _, d := range docs {
		if err := enc.Encode(d); err != nil {
			return nil, ErrParse
		}
	}
	if err := enc.Close(); err != nil {
		return nil, ErrParse
	}
	return buf.Bytes(), nil
}
