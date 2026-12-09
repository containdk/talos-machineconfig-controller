// Package approval works out the approval a MachineConfigSet's waiting
// rollout needs from its status, and writes it with a summary of what it
// approves. It reads only the object, so it needs no Git or Talos access.
package approval

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"text/tabwriter"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/yaml"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
	"github.com/containdk/talos-machineconfig-controller/internal/rollout"
)

// Formats of the approval.
const (
	// FormatApproval is the approvedReboot block of spec.rollout, as YAML.
	FormatApproval = "approval"
	// FormatJSONPatch is a one-operation RFC 6902 JSON Patch that adds the
	// approval at a caller-given path.
	FormatJSONPatch = "json-patch"
	// FormatConductorPatch is FormatJSONPatch at the path the Contain
	// tooling keeps a cluster's approval under, for `conductor patch clusters`.
	FormatConductorPatch = "conductor-patch"
)

// Formats lists the formats Write accepts.
var Formats = []string{FormatApproval, FormatJSONPatch, FormatConductorPatch}

// idPattern is the pattern the CRD enforces on spec.rollout.approvedReboot.id.
var idPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)

// ErrNothingToApprove means the set has no rollout that an approval would
// let continue. The error's text says why.
var ErrNothingToApprove = errors.New("nothing to approve")

// NewID returns an approval ID derived from now. Every call a second or more
// apart gives a new one, so an ID it returns was never used.
func NewID(now time.Time) string {
	return now.UTC().Format("20060102T150405Z")
}

// For returns the approval the set's rollout waits for, with the given ID.
// It fails with ErrNothingToApprove when the rollout does not wait for an
// approval, and when the ID is one the rollout already used or one the
// approval in effect already carries.
func For(set *v1alpha1.MachineConfigSet, id string) (v1alpha1.RebootApproval, error) {
	if !idPattern.MatchString(id) {
		return v1alpha1.RebootApproval{}, fmt.Errorf("approval ID %q does not match %s", id, idPattern)
	}
	ro := set.Status.Rollout
	if ro == nil {
		return v1alpha1.RebootApproval{}, fmt.Errorf("%w: the set has no rollout", ErrNothingToApprove)
	}
	if ro.Phase != v1alpha1.RolloutAwaitingApproval {
		return v1alpha1.RebootApproval{}, fmt.Errorf("%w: rollout %s is %s, not %s",
			ErrNothingToApprove, ro.Digest, ro.Phase, v1alpha1.RolloutAwaitingApproval)
	}
	cond := meta.FindStatusCondition(set.Status.Conditions, v1alpha1.ConditionApprovalRequired)
	used := cond != nil && cond.Reason == rollout.ReasonApprovalUsed
	inEffect := effectiveApproval(set)
	if inEffect.Digest == ro.Digest && !used {
		return v1alpha1.RebootApproval{}, fmt.Errorf("%w: %s already approves rollout %s%s; the controller has not acted on it yet",
			ErrNothingToApprove, inEffect.source, ro.Digest, idText(inEffect.ID))
	}
	if inEffect.Digest == ro.Digest && inEffect.ID == id {
		return v1alpha1.RebootApproval{}, fmt.Errorf("%w: rollout %s already used the approval%s; choose a new ID",
			ErrNothingToApprove, ro.Digest, idText(id))
	}
	if c := ro.Approval; c != nil && c.Digest == ro.Digest && c.ID == id {
		return v1alpha1.RebootApproval{}, fmt.Errorf("%w: run %s of rollout %s already used the approval%s; choose a new ID",
			ErrNothingToApprove, c.Run, ro.Digest, idText(id))
	}
	return v1alpha1.RebootApproval{Digest: ro.Digest, ID: id}, nil
}

// effective is the approval in effect and where it comes from.
type effective struct {
	v1alpha1.RebootApproval
	source string
}

// effectiveApproval returns the approval in effect for the set's rollout: the
// break-glass annotation when it names the rollout's digest, otherwise
// spec.rollout.approvedReboot. It follows the controller's choice.
func effectiveApproval(set *v1alpha1.MachineConfigSet) effective {
	var spec v1alpha1.RebootApproval
	if a := set.Spec.Rollout.ApprovedReboot; a != nil {
		spec = *a
	}
	var current string
	if ro := set.Status.Rollout; ro != nil {
		current = ro.Digest
	}
	digest, id, _ := strings.Cut(set.Annotations[v1alpha1.AnnotationApproveReboot], "/")
	ann := v1alpha1.RebootApproval{Digest: strings.TrimSpace(digest), ID: strings.TrimSpace(id)}
	if ann.Digest != current || ann == spec || (ann.ID != "" && !idPattern.MatchString(ann.ID)) {
		return effective{spec, "spec.rollout.approvedReboot"}
	}
	return effective{ann, "the " + v1alpha1.AnnotationApproveReboot + " annotation"}
}

func idText(id string) string {
	if id == "" {
		return " without an ID"
	}
	return fmt.Sprintf(" with ID %q", id)
}

// Output says how Write formats an approval.
type Output struct {
	// Format is one of Formats.
	Format string
	// PatchPath is the JSON Pointer FormatJSONPatch adds the approval at.
	PatchPath string
	// Cluster is the cluster FormatConductorPatch addresses.
	Cluster string
}

// conductorPath is where the Contain cluster type reads a cluster's
// approval from. The add needs clusterType.talosConfig to exist; the
// cluster type guarantees it, so the command does not create it.
const conductorPath = "/clusters/%s/spec/values/local/clusterType/talosConfig/approvedReboot"

// Write writes the approval in the output's format.
func Write(w io.Writer, a v1alpha1.RebootApproval, o Output) error {
	switch o.Format {
	case FormatApproval, "":
		b, err := yaml.Marshal(map[string]v1alpha1.RebootApproval{"approvedReboot": a})
		if err != nil {
			return err
		}
		_, err = w.Write(b)
		return err
	case FormatJSONPatch:
		if !strings.HasPrefix(o.PatchPath, "/") {
			return fmt.Errorf("format %s needs a patch path that starts with /", o.Format)
		}
		return writePatch(w, o.PatchPath, a)
	case FormatConductorPatch:
		if o.Cluster == "" {
			return fmt.Errorf("format %s needs a cluster name", o.Format)
		}
		return writePatch(w, fmt.Sprintf(conductorPath, escapePointer(o.Cluster)), a)
	default:
		return fmt.Errorf("unknown format %q; use one of %s", o.Format, strings.Join(Formats, ", "))
	}
}

func writePatch(w io.Writer, path string, a v1alpha1.RebootApproval) error {
	// add replaces a member that exists, so the patch applies whether or not
	// an earlier approval is still there.
	op := []map[string]any{{"op": "add", "path": path, "value": a}}
	b, err := json.Marshal(op)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "%s\n", b)
	return err
}

// escapePointer escapes a JSON Pointer reference token, RFC 6901.
func escapePointer(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "~", "~0"), "/", "~1")
}

// kubernetesSteps are the steps of a Kubernetes upgrade, in order.
var kubernetesSteps = []v1alpha1.KubernetesStep{
	v1alpha1.KubernetesStepAPIServer,
	v1alpha1.KubernetesStepControllerManagerScheduler,
	v1alpha1.KubernetesStepKubelet,
	v1alpha1.KubernetesStepConfiguration,
}

// WriteSummary writes what an approval of the set's rollout approves: the
// cluster, the digest, and per node its Talos versions, reboot paths, dry
// run and installer pull. It writes only what status holds, which never
// includes configuration or secret values.
func WriteSummary(w io.Writer, set *v1alpha1.MachineConfigSet) error {
	ro := set.Status.Rollout
	p := &printer{w: w}
	p.line("MachineConfigSet: %s/%s", set.Namespace, set.Name)
	p.line("Cluster:          %s", set.Spec.ClusterRef.Name)
	if set.Status.ObservedGeneration != set.Generation {
		p.line("Status:           observed generation %d of %d; the controller has not seen the latest spec",
			set.Status.ObservedGeneration, set.Generation)
	}
	if ro == nil {
		p.line("Rollout:          none")
		return p.err
	}
	p.line("Rollout digest:   %s", ro.Digest)
	p.line("Revision:         %s", ro.Revision)
	p.line("Phase:            %s", ro.Phase)
	if c := meta.FindStatusCondition(set.Status.Conditions, v1alpha1.ConditionApprovalRequired); c != nil {
		p.line("ApprovalRequired: %s, %s: %s", c.Status, c.Reason, c.Message)
	}
	if e := effectiveApproval(set); e.Digest != "" {
		p.line("In effect:        %s, digest %s%s", e.source, e.Digest, idText(e.ID))
	}
	if c := ro.Approval; c != nil {
		p.line("Used by this run: digest %s%s, run %s", c.Digest, idText(c.ID), c.Run)
	}
	if ro.KubernetesStep != "" {
		steps := make([]string, len(kubernetesSteps))
		for i, s := range kubernetesSteps {
			steps[i] = string(s)
			if s == ro.KubernetesStep {
				steps[i] = "[" + steps[i] + "]"
			}
		}
		p.line("Kubernetes steps: %s", strings.Join(steps, " -> "))
	}
	p.line("Reboot required:  %t", ro.RequiresReboot)
	p.line("")
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	p.w = tw
	p.line("NODE\tROLE\tPHASE\tTALOS\tINSTALLER\tDRY RUN\tREBOOT PATHS\tMESSAGE")
	for i := range set.Status.Nodes {
		n := &set.Status.Nodes[i]
		p.line("%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s", n.Name, dash(n.Role), n.Phase, talosVersions(n),
			installer(n), dryRun(n), dash(strings.Join(n.RebootPaths, ",")), dash(n.Message))
	}
	if p.err != nil {
		return p.err
	}
	return tw.Flush()
}

type printer struct {
	w   io.Writer
	err error
}

func (p *printer) line(format string, args ...any) {
	if p.err == nil {
		_, p.err = fmt.Fprintf(p.w, format+"\n", args...)
	}
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func talosVersions(n *v1alpha1.NodeStatus) string {
	if u := n.Upgrade; u != nil {
		return u.From + " -> " + u.To
	}
	return dash(n.TalosVersion)
}

func installer(n *v1alpha1.NodeStatus) string {
	switch u := n.Upgrade; {
	case u == nil:
		return "-"
	case u.Pulled:
		return "pulled"
	case u.PullError != "":
		return "pull failed"
	default:
		return "not pulled"
	}
}

func dryRun(n *v1alpha1.NodeStatus) string {
	la := n.LastAction
	switch {
	case la == nil || la.Type != string(rollout.ActionDryRun):
		return "-"
	case la.Rejected:
		return "rejected"
	case la.Acknowledged:
		return "passed"
	default:
		return "running"
	}
}
