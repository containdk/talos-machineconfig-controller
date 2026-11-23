package machineconfig

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"

	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/siderolabs/talos/pkg/machinery/config/encoder"
)

// Digest returns "sha256:<hex>" of the canonical encoding of a configuration,
// so two encodings of the same configuration have the same digest. The
// canonical encoding is the configuration loaded by the Talos machinery and
// encoded without comments or examples. cfg must be resolved: a tokenized
// configuration does not load.
func Digest(cfg []byte) (string, error) {
	c, err := configloader.NewFromBytes(cfg)
	if err != nil {
		// The loader quotes offending values, which may be secrets.
		return "", errors.New("the machine configuration does not load")
	}
	canonical, err := c.EncodeBytes(encoder.WithComments(encoder.CommentsDisabled))
	if err != nil {
		return "", errors.New("encoding the machine configuration")
	}
	sum := sha256.Sum256(canonical)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}
