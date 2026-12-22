// Command oneshot applies machine configuration to Talos nodes that run no
// Kubernetes, from local files and without a controller.
//
//	oneshot plan  --cluster-name edge --config-dir clusters/edge/talos \
//	              --talosconfig talosconfig --talos-secrets talos-secrets.yaml \
//	              --state edge.state.json
//	oneshot apply ... [--approve <digest>]
//
// docs/oneshot.md describes it.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/go-logr/logr"

	"github.com/containdk/talos-machineconfig-controller/internal/oneshot"
	"github.com/containdk/talos-machineconfig-controller/internal/talos"
)

// Exit codes. A rollout that waits for an approval has one of its own, so a
// script can tell it from a failure.
const (
	exitFailed           = 1
	exitUsage            = 2
	exitAwaitingApproval = 3
)

const usage = "usage: oneshot plan|apply [flags]; oneshot plan -h lists the flags"

var errUsage = errors.New("invalid usage")

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:], os.Stdout, os.Stderr, talos.NewFactory())
	stop()
	if err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintf(os.Stderr, "oneshot: %v\n", err)
	}
	os.Exit(exitCode(err))
}

func exitCode(err error) int {
	switch {
	case err == nil, errors.Is(err, flag.ErrHelp):
		return 0
	case errors.Is(err, errUsage):
		return exitUsage
	case errors.Is(err, oneshot.ErrAwaitingApproval):
		return exitAwaitingApproval
	}
	return exitFailed
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer, factory talos.Factory) error {
	if len(args) == 0 || (args[0] != "plan" && args[0] != "apply") {
		return fmt.Errorf("%w: %s", errUsage, usage)
	}
	o, timeout, err := parseFlags(args[0], args[1:], stderr)
	if err != nil {
		return err
	}
	// Logs carry names, digests and field paths, never configuration values.
	o.Log = logr.FromSlogHandler(slog.NewTextHandler(stderr, nil))
	o.Out = stdout
	o.Talos = factory
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if args[0] == "plan" {
		return oneshot.Plan(ctx, o)
	}
	return oneshot.Apply(ctx, o)
}

func parseFlags(command string, args []string, stderr io.Writer) (oneshot.Options, time.Duration, error) {
	var (
		o       oneshot.Options
		timeout time.Duration
	)
	fs := flag.NewFlagSet("oneshot "+command, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&o.Cluster, "cluster-name", "", "the name of the cluster in the state file")
	fs.StringVar(&o.ConfigDir, "config-dir", "", "the directory with one subdirectory per node, as docs/contract.md describes")
	fs.StringVar(&o.Talosconfig, "talosconfig", "", "the talosconfig file, with the os:admin role")
	fs.StringVar(&o.TalosSecrets, "talos-secrets", "", "the secrets bundle talosctl gen secrets writes")
	fs.StringVar(&o.StateFile, "state", "", "the file that keeps the rollout between runs")
	required := []string{"cluster-name", "config-dir", "talosconfig", "talos-secrets", "state"}
	fs.StringVar(&o.Context, "context", "", "the talosconfig context, if not its current one")
	fs.StringVar(&o.BootstrapSecrets, "bootstrap-secrets", "", "the file bootstrap-secret tokens are resolved from")
	fs.DurationVar(&timeout, "timeout", time.Hour, "how long to run; an unfinished rollout continues in the next run")
	if command == "apply" {
		fs.StringVar(&o.Approval, "approve", "", "approve the reboots and Talos upgrades of the rollout with this digest, as <digest> or <digest>/<id>")
		fs.BoolVar(&o.Resume, "resume", false, "continue a paused rollout")
		fs.DurationVar(&o.HealthTimeout, "health-timeout", 10*time.Minute, "how long a node may take to become healthy after a change")
		fs.DurationVar(&o.RebootTimeout, "reboot-timeout", 20*time.Minute, "how long a node may take to return after a reboot")
		fs.DurationVar(&o.Stabilization, "stabilization-period", 30*time.Second, "how long a node must stay healthy before a live change is kept")
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return o, 0, err
		}
		return o, 0, fmt.Errorf("%w: %w", errUsage, err)
	}
	if fs.NArg() > 0 {
		return o, 0, fmt.Errorf("%w: unexpected arguments: %v", errUsage, fs.Args())
	}
	var missing []string
	for _, name := range required {
		if fs.Lookup(name).Value.String() == "" {
			missing = append(missing, "--"+name)
		}
	}
	if len(missing) > 0 {
		return o, 0, fmt.Errorf("%w: missing %s", errUsage, strings.Join(missing, ", "))
	}
	return o, timeout, nil
}
