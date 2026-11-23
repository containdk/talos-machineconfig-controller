package machineconfig

import (
	"strconv"
	"strings"

	"go.yaml.in/yaml/v4"
)

// encoding is how a configuration field holds a bundle value.
type encoding int

const (
	// asInBundle: the field holds the bundle value byte for byte.
	asInBundle encoding = iota
	// rawPEM: the bundle holds base64 of a PEM block, the field holds the PEM itself.
	// The v1alpha1 document uses the bundle's base64; the multi-document kinds do not.
	rawPEM
)

// secretField maps one field of a configuration document to the value of
// talos-secrets.yaml that the generator writes into it.
type secretField struct {
	// kind of the document; v1alpha1Kind for the v1alpha1 document, which has none.
	kind string
	// path inside the document. "*" matches every sequence item, "#<n>" one
	// sequence item, and "name=<v>" the sequence items whose name is v.
	path   []string
	bundle string
	enc    encoding
}

const v1alpha1Kind = ""

// secretFields lists every field the Talos 1.14 generator fills from the
// secrets bundle, for the multi-document layout and the legacy v1alpha1 one.
// Public certificates are listed too: composed from the placeholder bundle,
// they would otherwise reach Git as placeholder certificates and reach the
// node unresolved.
var secretFields = []secretField{
	{kind: v1alpha1Kind, path: p("machine.token"), bundle: "trustdinfo.token"},
	{kind: v1alpha1Kind, path: p("machine.ca.crt"), bundle: "certs.os.crt"},
	{kind: v1alpha1Kind, path: p("machine.ca.key"), bundle: "certs.os.key"},
	{kind: v1alpha1Kind, path: p("cluster.id"), bundle: "cluster.id"},
	{kind: v1alpha1Kind, path: p("cluster.secret"), bundle: "cluster.secret"},
	{kind: v1alpha1Kind, path: p("cluster.token"), bundle: "secrets.bootstraptoken"},
	{kind: v1alpha1Kind, path: p("cluster.secretboxEncryptionSecret"), bundle: "secrets.secretboxencryptionsecret"},
	{kind: v1alpha1Kind, path: p("cluster.aescbcEncryptionSecret"), bundle: "secrets.aescbcencryptionsecret"},
	{kind: v1alpha1Kind, path: p("cluster.ca.crt"), bundle: "certs.k8s.crt"},
	{kind: v1alpha1Kind, path: p("cluster.ca.key"), bundle: "certs.k8s.key"},
	{kind: v1alpha1Kind, path: p("cluster.aggregatorCA.crt"), bundle: "certs.k8saggregator.crt"},
	{kind: v1alpha1Kind, path: p("cluster.aggregatorCA.key"), bundle: "certs.k8saggregator.key"},
	{kind: v1alpha1Kind, path: p("cluster.serviceAccount.key"), bundle: "certs.k8sserviceaccount.key"},
	{kind: v1alpha1Kind, path: p("cluster.etcd.ca.crt"), bundle: "certs.etcd.crt"},
	{kind: v1alpha1Kind, path: p("cluster.etcd.ca.key"), bundle: "certs.etcd.key"},

	{kind: "DiscoveryIdentityConfig", path: p("clusterID"), bundle: "cluster.id"},
	{kind: "DiscoveryIdentityConfig", path: p("clusterSecret"), bundle: "cluster.secret"},
	{kind: "KubeAPIServerCAConfig", path: p("issuingCA.cert"), bundle: "certs.k8s.crt", enc: rawPEM},
	{kind: "KubeAPIServerCAConfig", path: p("issuingCA.key"), bundle: "certs.k8s.key", enc: rawPEM},
	// The generator puts the cluster CA first; a patch may append more for a rotation.
	{kind: "KubeAPIServerCAConfig", path: p("acceptedCAs.#0"), bundle: "certs.k8s.crt", enc: rawPEM},
	{kind: "KubeAggregatorCAConfig", path: p("issuingCA.cert"), bundle: "certs.k8saggregator.crt", enc: rawPEM},
	{kind: "KubeAggregatorCAConfig", path: p("issuingCA.key"), bundle: "certs.k8saggregator.key", enc: rawPEM},
	{kind: "KubeServiceAccountConfig", path: p("issuer.privateKey"), bundle: "certs.k8sserviceaccount.key", enc: rawPEM},
	// The generator names the secretbox key key2 and the AES-CBC key key1, and
	// nests both under secretbox. The names must stay so etcd can decrypt.
	{kind: "KubeEtcdEncryptionConfig", path: p("config.resources.*.providers.*.secretbox.keys.name=key2.secret"), bundle: "secrets.secretboxencryptionsecret"},
	{kind: "KubeEtcdEncryptionConfig", path: p("config.resources.*.providers.*.secretbox.keys.name=key1.secret"), bundle: "secrets.aescbcencryptionsecret"},
}

func p(s string) []string { return strings.Split(s, ".") }

// documentKind returns the kind of a document, v1alpha1Kind for the v1alpha1
// document, and ok false for anything else.
func documentKind(doc *yaml.Node) (kind string, ok bool) {
	if doc.Kind != yaml.MappingNode {
		return "", false
	}
	if k := mapValue(doc, "kind"); k != nil {
		return k.Value, true
	}
	if v := mapValue(doc, "version"); v != nil && v.Value == "v1alpha1" {
		return v1alpha1Kind, true
	}
	return "", false
}

func mapValue(m *yaml.Node, key string) *yaml.Node {
	if m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

// find returns the scalar nodes at path below n.
func find(n *yaml.Node, path []string) []*yaml.Node {
	if len(path) == 0 {
		if n.Kind == yaml.ScalarNode {
			return []*yaml.Node{n}
		}
		return nil
	}
	seg, rest := path[0], path[1:]
	switch {
	case n.Kind == yaml.SequenceNode && seg == "*":
		var out []*yaml.Node
		for _, item := range n.Content {
			out = append(out, find(item, rest)...)
		}
		return out
	case n.Kind == yaml.SequenceNode && strings.HasPrefix(seg, "#"):
		i, err := strconv.Atoi(seg[1:])
		if err != nil || i < 0 || i >= len(n.Content) {
			return nil
		}
		return find(n.Content[i], rest)
	case n.Kind == yaml.SequenceNode && strings.HasPrefix(seg, "name="):
		var out []*yaml.Node
		for _, item := range n.Content {
			if name := mapValue(item, "name"); name != nil && name.Value == seg[len("name="):] {
				out = append(out, find(item, rest)...)
			}
		}
		return out
	case n.Kind == yaml.MappingNode:
		if v := mapValue(n, seg); v != nil {
			return find(v, rest)
		}
	}
	return nil
}

// eachSecretField calls fn for every scalar in docs that a secretField addresses.
func eachSecretField(docs []*yaml.Node, fn func(f secretField, n *yaml.Node) error) error {
	for _, doc := range docs {
		kind, ok := documentKind(doc)
		if !ok {
			continue
		}
		for _, f := range secretFields {
			if f.kind != kind {
				continue
			}
			for _, n := range find(doc, f.path) {
				if err := fn(f, n); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
