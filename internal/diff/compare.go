package diff

import (
	"encoding/pem"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/siderolabs/talos/pkg/machinery/config/config"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/siderolabs/talos/pkg/machinery/config/encoder"
	"sigs.k8s.io/yaml"
)

// ErrParse reports a configuration that could not be loaded or encoded. The
// underlying error is dropped on purpose: YAML and decoder errors can quote
// the offending value, which may be a secret.
var ErrParse = errors.New("cannot parse machine configuration")

// v1alpha1Kind is the kind the legacy root document reports.
const v1alpha1Kind = "v1alpha1"

// identifier matches a schema field name. A map with any other key holds
// free-form data, such as sysctl names or registry hosts, and is compared as
// a whole so that paths stay dotted and carry no user data.
var identifier = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]*$`)

// opaque names maps whose keys are free-form even when they look like field
// names, such as a label called "zone".
var opaque = map[string]bool{
	"annotations":     true,
	"env":             true,
	"extraArgs":       true,
	"extraConfig":     true,
	"labels":          true,
	"mirrors":         true,
	"nodeAnnotations": true,
	"nodeLabels":      true,
	"nodeTaints":      true,
	"params":          true,
	"sysctls":         true,
	"sysfs":           true,
	"taints":          true,
	"variables":       true,
}

type docKey struct {
	kind string
	name string
}

func (k docKey) String() string {
	if k.name == "" {
		return k.kind
	}

	return k.kind + "[" + k.name + "]"
}

// Compare parses both configurations, normalises them, and returns the changed
// paths with their class. Formatting, key order, comments and defaulted fields
// never count as changes.
//
// Each document is re-encoded with the Talos encoder, comments and examples
// disabled, and compared as a tree in which nil, empty maps and empty lists
// count as absent. Defaults are not applied: Talos persists the document as
// applied and returns it unchanged, so a field written out at its default
// value on one side only is reported as a change.
func Compare(desired, actual []byte) (Result, error) {
	want, err := load(desired)
	if err != nil {
		return Result{}, fmt.Errorf("desired: %w", err)
	}

	have, err := load(actual)
	if err != nil {
		return Result{}, fmt.Errorf("actual: %w", err)
	}

	keys := make(map[docKey]struct{}, len(want)+len(have))
	for k := range want {
		keys[k] = struct{}{}
	}

	for k := range have {
		keys[k] = struct{}{}
	}

	var changes []Change

	for k := range keys {
		w, inWant := want[k]
		h, inHave := have[k]

		var paths []string

		diffTree(&paths, "", w, h)

		if inWant != inHave {
			// A document added or removed is one change, as severe as its
			// most severe field: presence alone can matter, and a document
			// may mix live and reboot fields.
			class := classify(k.kind, "")
			for _, p := range paths {
				class = worst(class, classifyValue(k.kind, p, w, h))
			}

			changes = append(changes, Change{Path: k.String(), Class: class})

			continue
		}

		for _, p := range paths {
			changes = append(changes, Change{Path: displayPath(k, p), Class: classifyValue(k.kind, p, w, h)})
		}
	}

	if sameTrustedRoots(want, have) {
		for i := range changes {
			if strings.HasPrefix(changes[i].Path, trustedRootsKind) {
				changes[i].Class = Ignored
			}
		}
	}

	sort.Slice(changes, func(i, j int) bool { return changes[i].Path < changes[j].Path })

	return Result{Changes: changes}, nil
}

const trustedRootsKind = "TrustedRootsConfig"

// sameTrustedRoots reports whether both sides trust the same certificates.
// Talos writes one bundle from the certificates of every TrustedRootsConfig
// document, so renaming, splitting or merging the documents leaves it
// byte-identical in content. A change to the certificates themselves stays
// Reboot: processes that loaded the bundle keep the old roots until they
// restart.
func sameTrustedRoots(want, have map[docKey]any) bool {
	return slices.Equal(trustedRoots(want), trustedRoots(have))
}

// trustedRoots returns the certificates of every TrustedRootsConfig document,
// as sorted DER, or as trimmed text for content that is not PEM.
func trustedRoots(docs map[docKey]any) []string {
	var out []string

	for k, tree := range docs {
		if k.kind != trustedRootsKind {
			continue
		}

		m, _ := tree.(map[string]any)
		rest, _ := m["certificates"].(string)

		for {
			var block *pem.Block

			block, next := pem.Decode([]byte(rest))
			if block == nil {
				break
			}

			out = append(out, string(block.Bytes))
			rest = string(next)
		}

		if trimmed := strings.TrimSpace(rest); trimmed != "" {
			out = append(out, trimmed)
		}
	}

	sort.Strings(out)

	return out
}

// load decodes every document into a pruned generic tree. Validation is off:
// comparing must work on whatever the node holds, and the desired side is
// validated before it gets here.
func load(data []byte) (map[docKey]any, error) {
	provider, err := configloader.NewFromBytes(data, configloader.WithNoValidation())
	if err != nil {
		return nil, ErrParse
	}

	docs := make(map[docKey]any)

	for _, doc := range provider.Documents() {
		key := docKey{kind: doc.Kind()}
		if named, ok := doc.(config.NamedDocument); ok {
			key.name = named.Name()
		}

		raw, err := encoder.NewEncoder(doc, encoder.WithComments(encoder.CommentsDisabled)).Encode()
		if err != nil {
			return nil, ErrParse
		}

		var tree any
		if err := yaml.Unmarshal(raw, &tree); err != nil {
			return nil, ErrParse
		}

		docs[key] = prune(tree)
	}

	return docs, nil
}

// prune drops nil values, empty maps and empty lists, so that an omitted and
// an empty field compare equal.
func prune(v any) any {
	switch t := v.(type) {
	case map[string]any:
		for k, child := range t {
			if p := prune(child); p == nil {
				delete(t, k)
			} else {
				t[k] = p
			}
		}

		if len(t) == 0 {
			return nil
		}

		return t
	case []any:
		for i, child := range t {
			t[i] = prune(child)
		}

		if len(t) == 0 {
			return nil
		}

		return t
	default:
		return v
	}
}

// diffTree appends the paths at which a and b differ. Lists, scalars and
// free-form maps are leaves, so a reordered list or a changed label reports
// the containing path once.
func diffTree(out *[]string, path string, a, b any) {
	if reflect.DeepEqual(a, b) {
		return
	}

	am, aok := asMap(a)
	bm, bok := asMap(b)

	if !aok || !bok || !descend(path, am, bm) {
		*out = append(*out, path)

		return
	}

	for k, av := range am {
		diffTree(out, join(path, k), av, bm[k])
	}

	for k, bv := range bm {
		if _, ok := am[k]; !ok {
			diffTree(out, join(path, k), nil, bv)
		}
	}
}

// asMap treats an absent value as an empty map, so a subtree present on one
// side only is still walked to its leaves. Reporting it as a single path would
// let a Live prefix hide a Reboot exception beneath it.
func asMap(v any) (map[string]any, bool) {
	if v == nil {
		return map[string]any{}, true
	}

	m, ok := v.(map[string]any)

	return m, ok
}

func descend(path string, maps ...map[string]any) bool {
	if opaque[lastSegment(path)] {
		return false
	}

	for _, m := range maps {
		for k := range m {
			if !identifier.MatchString(k) {
				return false
			}
		}
	}

	return true
}

func join(path, key string) string {
	if path == "" {
		return key
	}

	return path + "." + key
}

func lastSegment(path string) string {
	return path[strings.LastIndex(path, ".")+1:]
}

// displayPath keeps v1alpha1 paths bare, as in machine.network.interfaces, and
// prefixes every other document with its kind and name.
func displayPath(k docKey, path string) string {
	if k.kind == v1alpha1Kind {
		if path == "" {
			return v1alpha1Kind
		}

		return path
	}

	if path == "" {
		return k.String()
	}

	return k.String() + "/" + path
}
