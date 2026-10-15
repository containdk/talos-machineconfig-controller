package machineconfig

import (
	"bytes"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/config/configpatcher"
	"github.com/siderolabs/talos/pkg/machinery/config/encoder"
	"github.com/siderolabs/talos/pkg/machinery/config/generate"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"github.com/siderolabs/talos/pkg/machinery/config/machine"
	"github.com/siderolabs/talos/pkg/machinery/config/validation"
	"github.com/siderolabs/talos/pkg/machinery/gendata"
	"github.com/siderolabs/talos/pkg/machinery/version"
	"go.yaml.in/yaml/v4"
)

// Defaults of `talosctl gen config` v1.14.1 that bob does not override. The
// cluster type's patches set the installer and the install disk.
const (
	defaultInstallDisk = "/dev/sda"
	defaultDNSDomain   = "cluster.local"
	// images.DefaultInstallerImageSchematic in the talos module, which the
	// machinery module does not carry.
	defaultInstallerSchematic = "376567988ad370138ad8b2698212367b8edcb69b5fd68c80be1f2ec7d603b4ba"
)

func defaultInstallImage() string {
	return gendata.ImageFactory + "/metal-installer/" + defaultInstallerSchematic + ":" + version.Tag
}

// Compose generates the base configuration for opts.Role from opts.SecretsBundle,
// applies opts.Patches in order, and validates the result in strict mode.
//
// It is `talosctl gen config <name> <endpoint> --with-secrets <bundle>
// --talos-version <v> --kubernetes-version <v> --with-docs=false
// --with-examples=false` followed by `talosctl machineconfig patch` with each
// patch, and `talosctl validate --mode metal --strict`.
func Compose(opts ComposeOptions) ([]byte, error) {
	if err := opts.check(); err != nil {
		return nil, err
	}
	contract, err := config.ParseContractFromVersion(opts.TalosVersion)
	if err != nil {
		return nil, fmt.Errorf("talos version %q: %w", opts.TalosVersion, err)
	}
	bundle, err := loadBundle(opts.SecretsBundle)
	if err != nil {
		return nil, err
	}
	if err := bundle.Validate(contract); err != nil {
		return nil, fmt.Errorf("validating the secrets bundle: %w", err)
	}

	input, err := generate.NewInput(
		opts.ClusterName,
		opts.Endpoint,
		strings.TrimPrefix(opts.KubernetesVersion, "v"),
		generate.WithVersionContract(contract),
		generate.WithSecretsBundle(bundle),
		generate.WithInstallDisk(defaultInstallDisk),
		generate.WithInstallImage(defaultInstallImage()),
		generate.WithAdditionalSubjectAltNames([]string{}),
		generate.WithDNSDomain(defaultDNSDomain),
		generate.WithClusterDiscovery(true),
	)
	if err != nil {
		return nil, fmt.Errorf("preparing generation: %w", err)
	}
	machineType := machine.TypeControlPlane
	if opts.Role == RoleWorker {
		machineType = machine.TypeWorker
	}
	base, err := input.Config(machineType)
	if err != nil {
		return nil, fmt.Errorf("generating the %s configuration: %w", opts.Role, err)
	}

	cfgIn := configpatcher.WithConfig(base)
	for i, raw := range opts.Patches {
		patch, err := configpatcher.LoadPatch(raw)
		if err != nil {
			return nil, fmt.Errorf("loading patch %d: %w", i+1, err)
		}
		if cfgIn, err = configpatcher.Apply(cfgIn, []configpatcher.Patch{patch}); err != nil {
			return nil, fmt.Errorf("applying patch %d: %w", i+1, err)
		}
	}
	cfg, err := cfgIn.Config()
	if err != nil {
		return nil, fmt.Errorf("loading the patched configuration: %w", err)
	}
	if _, err := cfg.ValidateAsClient(metalMode{}, validation.WithLocal(), validation.WithStrict()); err != nil {
		return nil, fmt.Errorf("validating the %s configuration: %w", opts.Role, err)
	}
	return cfg.EncodeBytes(encoder.WithComments(encoder.CommentsDisabled))
}

func (o ComposeOptions) check() error {
	var errs []error
	if o.ClusterName == "" {
		errs = append(errs, errors.New("cluster name is empty"))
	}
	if u, err := url.Parse(o.Endpoint); err != nil || u.Scheme != "https" || u.Host == "" {
		errs = append(errs, fmt.Errorf("endpoint %q is not an https:// URL", o.Endpoint))
	}
	if o.Role != RoleControlPlane && o.Role != RoleWorker {
		errs = append(errs, fmt.Errorf("unknown role %q", o.Role))
	}
	if o.TalosVersion == "" {
		errs = append(errs, errors.New("talos version is empty"))
	}
	if o.KubernetesVersion == "" {
		errs = append(errs, errors.New("kubernetes version is empty"))
	}
	if len(o.SecretsBundle) == 0 {
		errs = append(errs, errors.New("secrets bundle is empty"))
	}
	return errors.Join(errs...)
}

// loadBundle is secrets.LoadBundle from bytes. The fixed clock keeps generation
// free of the current time; the bundle only uses it to sign client
// certificates, which a machine configuration does not hold.
func loadBundle(b []byte) (*secrets.Bundle, error) {
	bundle := &secrets.Bundle{Clock: secrets.NewFixedClock(time.Unix(0, 0))}
	if err := yaml.NewDecoder(bytes.NewReader(b)).Decode(bundle); err != nil {
		// The YAML library quotes the offending value in some errors.
		return nil, errors.New("the secrets bundle does not parse as talos-secrets.yaml")
	}
	return bundle, nil
}

// metalMode is runtime.ModeMetal, which lives in an internal package of Talos.
type metalMode struct{}

func (metalMode) String() string        { return "metal" }
func (metalMode) RequiresInstall() bool { return true }
func (metalMode) InContainer() bool     { return false }
