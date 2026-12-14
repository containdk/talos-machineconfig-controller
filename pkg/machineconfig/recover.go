package machineconfig

import (
	"errors"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"github.com/siderolabs/talos/pkg/machinery/config/machine"
	"go.yaml.in/yaml/v4"
)

// ErrNotControlPlane is returned by SecretsFromConfig for a configuration
// that does not hold the cluster's keys, such as a worker's.
var ErrNotControlPlane = errors.New("the configuration is not a control plane's and does not hold the cluster's keys")

// SecretsFromConfig derives talos-secrets.yaml from a control plane's
// resolved machine configuration, as `talosctl gen secrets
// --from-controlplane-config` does. A running control plane holds every value
// of the bundle, so a client allowed to read its configuration can recover
// the bundle instead of keeping a copy.
//
// Errors never quote the configuration.
func SecretsFromConfig(cfg []byte) ([]byte, error) {
	c, err := configloader.NewFromBytes(cfg)
	if err != nil {
		return nil, errors.New("the configuration does not parse")
	}
	if c.Machine() == nil || c.Cluster() == nil || c.Machine().Type() != machine.TypeControlPlane {
		return nil, ErrNotControlPlane
	}
	// The clock only signs client certificates, which the bundle does not hold.
	b, err := secrets.NewBundleFromConfig(secrets.NewFixedClock(time.Unix(0, 0)), c)
	if err != nil {
		return nil, errors.New("the configuration does not yield a secrets bundle")
	}
	if b.Certs == nil || b.Certs.OS == nil || len(b.Certs.OS.Key) == 0 ||
		b.Certs.K8s == nil || len(b.Certs.K8s.Key) == 0 {
		return nil, ErrNotControlPlane
	}
	out, err := yaml.Marshal(b)
	if err != nil {
		return nil, errors.New("encoding the recovered secrets bundle")
	}
	return out, nil
}
