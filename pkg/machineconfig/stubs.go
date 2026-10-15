package machineconfig

// This file holds the signatures other packages build against.
// Each function moves to its own file when implemented; delete this file then.

import (
	"errors"
	"io/fs"
)

var errNotImplemented = errors.New("not implemented")

// LoadDir reads every <dir>/<node>/ with a machineconfig.yaml and node.yaml from fsys.
// It fails on a directory with only one of the two files, on a node.yaml whose
// name differs from its directory, and on duplicate addresses.
func LoadDir(fsys fs.FS, dir string) ([]NodeConfig, error) { return nil, errNotImplemented }

// Resolve replaces every token in a tokenized configuration from s, then parses
// and validates the result. It returns ErrUnresolvedToken if any token remains.
func Resolve(tokenized []byte, s Secrets) ([]byte, error) { return nil, errNotImplemented }

// Tokenize replaces every secret-bearing field of a resolved configuration with
// its ${talos-secret:<path>} token. ${bootstrap-secret:...} tokens pass through.
func Tokenize(resolved []byte) ([]byte, error) { return nil, errNotImplemented }

// Compose generates the base configuration for opts.Role from opts.SecretsBundle,
// applies opts.Patches in order, and validates the result in strict mode.
func Compose(opts ComposeOptions) ([]byte, error) { return nil, errNotImplemented }

// PlaceholderSecrets returns a fixed, valid talos-secrets.yaml whose values are
// recognisable placeholders. Composing with it is deterministic.
func PlaceholderSecrets() []byte { return nil }

// Digest returns "sha256:<hex>" of the canonical encoding of a configuration,
// so two encodings of the same configuration have the same digest.
func Digest(cfg []byte) (string, error) { return "", errNotImplemented }
