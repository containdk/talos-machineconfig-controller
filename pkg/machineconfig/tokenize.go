package machineconfig

import (
	"encoding/base64"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/siderolabs/talos/pkg/machinery/config/encoder"
	"github.com/siderolabs/talos/pkg/machinery/config/validation"
	"go.yaml.in/yaml/v4"
)

// Tokenize replaces every secret-bearing field of a resolved configuration with
// its ${talos-secret:<path>} token. ${bootstrap-secret:...} tokens pass through.
//
// It works on the YAML tree rather than the typed configuration, because a
// token is not valid where the type expects base64.
func Tokenize(resolved []byte) ([]byte, error) {
	docs, err := decodeDocs(resolved)
	if err != nil {
		return nil, err
	}
	err = eachSecretField(docs, func(f secretField, n *yaml.Node) error {
		if n.Value != "" {
			setString(n, TalosSecretToken(f.bundle))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return encodeDocs(docs)
}

// Resolve replaces every token in a tokenized configuration from s, then parses
// and validates the result in strict mode for metal. It returns the resolved
// configuration in canonical encoding, or an error wrapping ErrUnresolvedToken
// if any token remains.
func Resolve(tokenized []byte, s Secrets) ([]byte, error) {
	bundle, err := decodeBundle(s.TalosSecrets)
	if err != nil {
		return nil, err
	}
	bootstrap, err := decodeBootstrapSecrets(s.BootstrapSecrets)
	if err != nil {
		return nil, err
	}
	docs, err := decodeDocs(tokenized)
	if err != nil {
		return nil, err
	}

	err = eachSecretField(docs, func(f secretField, n *yaml.Node) error {
		m := talosSecretToken.FindStringSubmatch(n.Value)
		if m == nil {
			return nil
		}
		v, err := bundleValue(bundle, m[1], f.enc)
		if err != nil {
			return err
		}
		setString(n, v)
		return nil
	})
	if err != nil {
		return nil, err
	}

	used := map[string]bool{}
	for _, doc := range docs {
		if err := walkScalars(doc, func(n *yaml.Node) error {
			for _, m := range bootstrapSecretToken.FindAllStringSubmatch(n.Value, -1) {
				used[m[1]+"."+m[2]] = true
			}
			return substituteBootstrap(n, bootstrap)
		}); err != nil {
			return nil, err
		}
		// A talos-secret token outside the known fields, or a malformed token, is left.
		if err := walkScalars(doc, func(n *yaml.Node) error {
			if t := unresolved(n.Value); t != "" {
				return unresolvedError(t)
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}

	out, err := encodeDocs(docs)
	if err != nil {
		return nil, err
	}
	cfg, err := configloader.NewFromBytes(out)
	if err != nil {
		// The loader quotes offending values, and these are now secrets.
		return nil, errors.New("the resolved machine configuration does not load; validate the tokenized form for the cause")
	}
	if _, err := cfg.ValidateAsClient(metalMode{}, validation.WithLocal(), validation.WithStrict()); err != nil {
		return nil, resolvedInvalidError(err, docs, used)
	}
	return cfg.EncodeBytes(encoder.WithComments(encoder.CommentsDisabled))
}

// resolvedInvalidError names the document and field each problem is in. A
// problem whose message would quote a value, which may now be a secret, is
// named by its document alone. When anything was hidden, the substituted
// bootstrap secrets are listed as the place to look.
func resolvedInvalidError(err error, docs []*yaml.Node, used map[string]bool) error {
	problems, hidden := validationProblems(err, docs)
	msg := strings.Join(problems, "; ")
	if !hidden {
		return fmt.Errorf("%w: %s", ErrResolvedInvalid, msg)
	}
	if len(used) == 0 {
		return fmt.Errorf("%w: %s; no bootstrap secret was substituted, so check the talos-secrets.yaml bundle", ErrResolvedInvalid, msg)
	}
	names := make([]string, 0, len(used))
	for n := range used {
		names = append(names, n)
	}
	sort.Strings(names)
	return fmt.Errorf("%w: %s; check the bootstrap secrets substituted into it: %s", ErrResolvedInvalid, msg, strings.Join(names, ", "))
}

func substituteBootstrap(n *yaml.Node, secrets map[string]map[string]string) error {
	var missing string
	v := bootstrapSecretToken.ReplaceAllStringFunc(n.Value, func(tok string) string {
		m := bootstrapSecretToken.FindStringSubmatch(tok)
		v := secrets[m[1]][m[2]]
		if v == "" && missing == "" {
			missing = tok
		}
		return v
	})
	if missing != "" {
		return unresolvedError(missing)
	}
	if v != n.Value {
		setString(n, v)
	}
	return nil
}

// decodeBundle parses talos-secrets.yaml as a tree, so a value is addressed by
// the same path the token names.
func decodeBundle(b []byte) (*yaml.Node, error) {
	docs, err := decodeDocs(b)
	if err != nil {
		// The YAML library quotes the offending value in some errors.
		return nil, errors.New("talos-secrets.yaml does not parse as YAML")
	}
	if len(docs) != 1 || docs[0].Kind != yaml.MappingNode {
		return nil, errors.New("talos-secrets.yaml must hold one mapping")
	}
	return docs[0], nil
}

func bundleValue(bundle *yaml.Node, path string, enc encoding) (string, error) {
	nodes := find(bundle, p(path))
	if len(nodes) != 1 || nodes[0].Value == "" {
		return "", unresolvedError(TalosSecretToken(path))
	}
	v := nodes[0].Value
	switch enc {
	case asInBundle:
		return v, nil
	case rawPEM:
		pem, err := base64.StdEncoding.DecodeString(v)
		if err != nil {
			return "", fmt.Errorf("talos-secrets.yaml: %s is not base64", path)
		}
		return string(pem), nil
	}
	return "", fmt.Errorf("unknown encoding %d", enc)
}

func decodeBootstrapSecrets(b []byte) (map[string]map[string]string, error) {
	secrets := map[string]map[string]string{}
	if len(b) == 0 {
		return secrets, nil
	}
	// The YAML library quotes the offending value in some errors.
	if err := yaml.Unmarshal(b, &secrets); err != nil {
		return nil, errors.New("bootstrap-secrets.yaml is not a mapping of groups to string keys and values")
	}
	return secrets, nil
}
