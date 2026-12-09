// Command approval prints the approval a MachineConfigSet's rollout waits for,
// with a summary of what it approves. It reads the MachineConfigSet from the
// Kubernetes API and needs no Git or Talos credentials.
//
//	approval [--kubeconfig <file>] [--context <name>] [-n <namespace>] <name> \
//	         [--id <id>] [--format approval|json-patch|conductor-patch] \
//	         [--patch-path <pointer>] [--cluster <name>]
//
// The approval goes to standard output and the summary to standard error, so
// the output can be piped into the tool that commits it. The exit code is 0
// when an approval was printed, 2 when there is nothing to approve, and 1 on
// any other error.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
	"github.com/containdk/talos-machineconfig-controller/internal/approval"
)

const (
	exitError   = 1
	exitNothing = 2
)

func main() {
	os.Exit(run(context.Background(), os.Args[1:], os.Stdout, os.Stderr, loadSet, time.Now))
}

type options struct {
	kubeconfig, kubeContext, namespace, name string
	id                                       string
	output                                   approval.Output
}

func parseFlags(args []string, stderr io.Writer) (options, error) {
	var o options
	fs := flag.NewFlagSet("approval", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: approval [flags] <MachineConfigSet name>")
		fs.PrintDefaults()
	}
	fs.StringVar(&o.kubeconfig, "kubeconfig", "", "the kubeconfig file; the usual kubeconfig rules apply when empty")
	fs.StringVar(&o.kubeContext, "context", "", "the kubeconfig context")
	fs.StringVar(&o.namespace, "n", "", "the namespace of the MachineConfigSet; the context's namespace when empty")
	fs.StringVar(&o.namespace, "namespace", "", "the same as -n")
	fs.StringVar(&o.id, "id", "", "the approval ID; a new one derived from the current time when empty")
	fs.StringVar(&o.output.Format, "format", approval.FormatApproval, "the approval's format: "+strings.Join(approval.Formats, ", "))
	fs.StringVar(&o.output.PatchPath, "patch-path", "", "the JSON Pointer a json-patch adds the approval at")
	fs.StringVar(&o.output.Cluster, "cluster", "", "the cluster a conductor-patch addresses; the set's spec.clusterRef.name when empty")
	// Flags may follow the name, as in kubectl.
	var rest []string
	for {
		if err := fs.Parse(args); err != nil {
			return o, err
		}
		if fs.NArg() == 0 {
			break
		}
		rest = append(rest, fs.Arg(0))
		args = fs.Args()[1:]
	}
	if len(rest) != 1 {
		return o, errors.New("give the name of one MachineConfigSet")
	}
	o.name = rest[0]
	if !slices.Contains(approval.Formats, o.output.Format) {
		return o, fmt.Errorf("unknown format %q; use one of %s", o.output.Format, strings.Join(approval.Formats, ", "))
	}
	if o.output.Format == approval.FormatJSONPatch && o.output.PatchPath == "" {
		return o, errors.New("--format json-patch needs --patch-path")
	}
	return o, nil
}

type setLoader func(ctx context.Context, o options) (*v1alpha1.MachineConfigSet, error)

func run(ctx context.Context, args []string, stdout, stderr io.Writer, load setLoader, now func() time.Time) int {
	o, err := parseFlags(args, stderr)
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		fmt.Fprintf(stderr, "approval: %v\n", err)
		return exitError
	}
	set, err := load(ctx, o)
	if err != nil {
		fmt.Fprintf(stderr, "approval: %v\n", err)
		return exitError
	}
	if err := approval.WriteSummary(stderr, set); err != nil {
		fmt.Fprintf(stderr, "approval: %v\n", err)
		return exitError
	}
	fmt.Fprintln(stderr)
	id := o.id
	if id == "" {
		id = approval.NewID(now())
	}
	a, err := approval.For(set, id)
	if errors.Is(err, approval.ErrNothingToApprove) {
		fmt.Fprintf(stderr, "approval: %v\n", err)
		return exitNothing
	}
	if err != nil {
		fmt.Fprintf(stderr, "approval: %v\n", err)
		return exitError
	}
	if o.output.Cluster == "" {
		o.output.Cluster = set.Spec.ClusterRef.Name
	}
	if err := approval.Write(stdout, a, o.output); err != nil {
		fmt.Fprintf(stderr, "approval: %v\n", err)
		return exitError
	}
	return 0
}

func loadSet(ctx context.Context, o options) (*v1alpha1.MachineConfigSet, error) {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	rules.ExplicitPath = o.kubeconfig
	cc := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{CurrentContext: o.kubeContext})
	ns := o.namespace
	if ns == "" {
		var err error
		if ns, _, err = cc.Namespace(); err != nil {
			return nil, err
		}
	}
	cfg, err := cc.ClientConfig()
	if err != nil {
		return nil, err
	}
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		return nil, err
	}
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return nil, err
	}
	var set v1alpha1.MachineConfigSet
	if err := c.Get(ctx, types.NamespacedName{Namespace: ns, Name: o.name}, &set); err != nil {
		return nil, fmt.Errorf("reading MachineConfigSet %s/%s: %w", ns, o.name, err)
	}
	return &set, nil
}
