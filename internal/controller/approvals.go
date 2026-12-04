package controller

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/siderolabs/talos/pkg/machinery/meta"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
	"github.com/containdk/talos-machineconfig-controller/internal/rollout"
	"github.com/containdk/talos-machineconfig-controller/internal/talos"
)

// approvalMetaKey is the META key the controller records approval uses in.
// Talos reserves three keys for users; the value carries a header, so a key
// another tool uses is recognised and never overwritten. Decision 32.
const approvalMetaKey = meta.UserReserved3

const (
	approvalHeader = "talos-machineconfig-controller/approvals/v1"
	// maxApprovalRecords bounds the value. Only the approval in effect is
	// ever looked up, and it is the newest record unless the same cluster
	// was approved this many times since.
	maxApprovalRecords = 8
)

// errForeignMeta means the approval key holds a value this controller did not write.
var errForeignMeta = errors.New("META key holds a value the controller did not write")

var (
	runPattern = regexp.MustCompile(`^[0-9]{1,20}$`)
	idPattern  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)
	digestLine = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
)

// encodeApprovals writes the records newest first, one per line after the header.
func encodeApprovals(recs []rollout.ApprovalRecord) []byte {
	var b strings.Builder
	b.WriteString(approvalHeader + "\n")
	for _, r := range recs {
		line := r.Digest + " " + r.Run
		if r.ID != "" {
			line += " " + r.ID
		}
		b.WriteString(line + "\n")
	}
	return []byte(b.String())
}

// decodeApprovals parses a value encodeApprovals wrote. Anything else is
// errForeignMeta: the controller never rewrites what it does not understand.
func decodeApprovals(v string) ([]rollout.ApprovalRecord, error) {
	lines := strings.Split(strings.TrimRight(v, "\n"), "\n")
	if lines[0] != approvalHeader {
		return nil, errForeignMeta
	}
	recs := make([]rollout.ApprovalRecord, 0, len(lines)-1)
	for _, l := range lines[1:] {
		f := strings.Split(l, " ")
		if len(f) < 2 || len(f) > 3 || !digestLine.MatchString(f[0]) || !runPattern.MatchString(f[1]) {
			return nil, errForeignMeta
		}
		r := rollout.ApprovalRecord{Digest: f[0], Run: f[1]}
		if len(f) == 3 {
			if !idPattern.MatchString(f[2]) {
				return nil, errForeignMeta
			}
			r.ID = f[2]
		}
		recs = append(recs, r)
	}
	return recs, nil
}

// readApprovals adds the approval uses the node records to its observation.
// It returns a note for the node's status when the read fails; Decide then
// sees no record from the node.
func readApprovals(ctx context.Context, tcl talos.Client, addr string, o *rollout.Observation) string {
	v, found, err := tcl.MetaValue(ctx, addr, approvalMetaKey)
	if err != nil {
		return fmt.Sprintf("approval records: %v", err)
	}
	if !found {
		return ""
	}
	recs, err := decodeApprovals(v)
	if err != nil {
		o.ApprovalKeyForeign = true
		return fmt.Sprintf("approval records: META key 0x%02x: %v", approvalMetaKey, err)
	}
	o.ApprovalRecords = recs
	return ""
}

// recordApproval adds rec to the node's approval records, newest first. It
// writes nothing when the node already records it.
func recordApproval(ctx context.Context, tcl talos.Client, addr string, rec rollout.ApprovalRecord) error {
	v, found, err := tcl.MetaValue(ctx, addr, approvalMetaKey)
	if err != nil {
		return err
	}
	var recs []rollout.ApprovalRecord
	if found {
		if recs, err = decodeApprovals(v); err != nil {
			return fmt.Errorf("META key 0x%02x: %w", approvalMetaKey, err)
		}
	}
	if slices.Contains(recs, rec) {
		return nil
	}
	recs = append([]rollout.ApprovalRecord{rec}, recs...)
	recs = recs[:min(len(recs), maxApprovalRecords)]
	return tcl.WriteMeta(ctx, addr, approvalMetaKey, encodeApprovals(recs))
}

// needsApprovalRecord reports whether an action disrupts or upgrades a node
// under the rollout's approval, so its use must be on the node first.
func (a *actionRun) needsApprovalRecord(t rollout.ActionType) bool {
	if t.Disrupts() {
		return true
	}
	// A try and a commit of a Kubernetes step are live, but they upgrade
	// Kubernetes under the approval.
	return (t == rollout.ActionApplyTry || t == rollout.ActionCommit) && len(rollout.StepComponents(a.obs.Step)) > 0
}

// ensureApprovalRecord makes sure the node's META records the approval use
// in status before an action that needs the approval runs on it, and writes
// it to every other reachable node that lacks it, best effort, so the use
// outlives the loss of some nodes. A disruptive action without a recorded
// use is refused: Decide claims the approval before it emits one.
func (a *actionRun) ensureApprovalRecord(ctx context.Context, node string) error {
	var c *v1alpha1.ApprovalClaim
	if ro := a.set.Status.Rollout; ro != nil {
		c = ro.Approval
	}
	if c == nil {
		return errors.New("the rollout records no use of an approval; refusing an action that needs one")
	}
	rec := rollout.ApprovalRecord{Digest: c.Digest, ID: c.ID, Run: c.Run}
	if slices.Contains(a.obs.Nodes[node].ApprovalRecords, rec) {
		return nil
	}
	addr, err := a.address(node)
	if err != nil {
		return err
	}
	if err := recordApproval(ctx, a.obs.Talos, addr, rec); err != nil {
		return fmt.Errorf("recording the use of the approval on the node: %w", err)
	}
	a.markRecorded(node, rec)
	a.r.event(a.set, false, rollout.ReasonApprovalUsed, fmt.Sprintf("run %s of rollout digest %s uses the approval%s; recorded on node %s",
		rec.Run, rec.Digest, approvalIDText(rec.ID), node))
	log := ctrl.LoggerFrom(ctx)
	for name, o := range a.obs.Nodes {
		if name == node || !o.TalosReachable || slices.Contains(o.ApprovalRecords, rec) {
			continue
		}
		if err := recordApproval(ctx, a.obs.Talos, a.obs.Addresses[name], rec); err != nil {
			log.Error(err, "recording the use of the approval on another node", "node", name)
			continue
		}
		a.markRecorded(name, rec)
	}
	return nil
}

func (a *actionRun) markRecorded(node string, rec rollout.ApprovalRecord) {
	o := a.obs.Nodes[node]
	o.ApprovalRecords = append(o.ApprovalRecords, rec)
	a.obs.Nodes[node] = o
}

func approvalIDText(id string) string {
	if id == "" {
		return ""
	}
	return fmt.Sprintf(" with ID %q", id)
}
