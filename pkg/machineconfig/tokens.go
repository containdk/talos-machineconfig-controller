package machineconfig

import (
	"fmt"
	"regexp"
	"strings"
)

//nolint:gosec // G101: token prefixes, not credentials.
const (
	talosSecretPrefix     = "${talos-secret:"
	bootstrapSecretPrefix = "${bootstrap-secret:"
	maxTokenLen           = 128
)

var (
	// talosSecretToken is a whole scalar naming a value in talos-secrets.yaml.
	talosSecretToken = regexp.MustCompile(`^\$\{talos-secret:([a-z0-9]+(?:\.[a-z0-9]+)*)\}$`)
	// bootstrapSecretToken names a value in bootstrap-secrets.yaml; it may sit anywhere in a string.
	bootstrapSecretToken = regexp.MustCompile(`\$\{bootstrap-secret:([A-Za-z0-9_-]+)\.([A-Za-z0-9_-]+)\}`)
)

// TalosSecretToken returns the token for a path in talos-secrets.yaml.
func TalosSecretToken(bundlePath string) string {
	return talosSecretPrefix + bundlePath + "}"
}

// unresolved reports the first token prefix left in s, or "".
func unresolved(s string) string {
	for _, p := range []string{talosSecretPrefix, bootstrapSecretPrefix} {
		if i := strings.Index(s, p); i >= 0 {
			// Text past a malformed token may be configuration content, so it is not quoted.
			end := strings.IndexByte(s[i:], '}')
			if end < 0 || end > maxTokenLen {
				return p + "... (malformed)"
			}
			return s[i : i+end+1]
		}
	}
	return ""
}

func unresolvedError(token string) error {
	return fmt.Errorf("%w: %s", ErrUnresolvedToken, token)
}
