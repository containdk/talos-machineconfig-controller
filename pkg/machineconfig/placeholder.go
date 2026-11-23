package machineconfig

import (
	"bytes"
	_ "embed"
)

//go:embed placeholder/talos-secrets.yaml
var placeholderSecrets []byte

// PlaceholderSecrets returns a fixed, valid talos-secrets.yaml whose tokens and
// IDs are recognisable placeholders. It is never used on a node: composing
// with it is deterministic, and Tokenize removes every value it contributes.
func PlaceholderSecrets() []byte {
	return bytes.Clone(placeholderSecrets)
}
