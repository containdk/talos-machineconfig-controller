package machineconfig

import (
	"bytes"
	"errors"
	"fmt"
	"io"

	"go.yaml.in/yaml/v4"
)

// The Talos encoder indents by four; matching it keeps tokenized files close
// to what talosctl writes.
const yamlIndent = 4

// decodeDocs parses every document of a YAML stream into its root node.
// Empty documents are dropped.
func decodeDocs(b []byte) ([]*yaml.Node, error) {
	dec := yaml.NewDecoder(bytes.NewReader(b))
	var docs []*yaml.Node
	for {
		var doc yaml.Node
		err := dec.Decode(&doc)
		if errors.Is(err, io.EOF) {
			return docs, nil
		}
		if err != nil {
			return nil, fmt.Errorf("parsing YAML document %d: %w", len(docs)+1, err)
		}
		if doc.Kind == yaml.DocumentNode && len(doc.Content) == 1 {
			docs = append(docs, doc.Content[0])
		}
	}
}

func encodeDocs(docs []*yaml.Node) ([]byte, error) {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(yamlIndent)
	for _, d := range docs {
		if err := enc.Encode(d); err != nil {
			return nil, fmt.Errorf("encoding YAML: %w", err)
		}
	}
	if err := enc.Close(); err != nil {
		return nil, fmt.Errorf("encoding YAML: %w", err)
	}
	return buf.Bytes(), nil
}

// walkScalars calls fn for every scalar value below n. Mapping keys are skipped.
func walkScalars(n *yaml.Node, fn func(*yaml.Node) error) error {
	switch n.Kind {
	case yaml.ScalarNode:
		return fn(n)
	case yaml.MappingNode:
		for i := 1; i < len(n.Content); i += 2 {
			if err := walkScalars(n.Content[i], fn); err != nil {
				return err
			}
		}
	case yaml.SequenceNode, yaml.DocumentNode:
		for _, c := range n.Content {
			if err := walkScalars(c, fn); err != nil {
				return err
			}
		}
	case yaml.AliasNode:
		// Aliases point at nodes walked where they are defined.
	}
	return nil
}

// setString replaces a scalar's value and lets the encoder pick its style.
func setString(n *yaml.Node, v string) {
	n.Kind = yaml.ScalarNode
	n.Tag = "!!str"
	n.Value = v
	n.Style = 0
}
