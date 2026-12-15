package controller

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// notStallReasons are the reason constants that never become the reason of
// the Stalled condition: event reasons, and reasons of other conditions.
var notStallReasons = map[string]bool{
	// Events of a rollout that is moving.
	"RolloutStarted": true, "RolloutResumed": true, "RolloutCompleted": true, "RolloutReplaced": true,
	"NodeCompleted": true, "NodeRemoved": true, "NodeDraining": true, "NodeRebooting": true,
	"NodeUpgrading": true, "NodeUpgraded": true, "RebootReissued": true, "KubernetesUpgradeStep": true,
	"NodeHeld": true, "NodeReleased": true, "HandingOver": true, "HandoverAccepted": true,
	"TakeoverVerified": true, "UpgradeWindowClosed": true, "ApprovalUsed": true,
	"ActionFailed": true, "BreakGlassApproval": true, "EtcdLeadershipForfeited": true,
	"NodeInMaintenance": true,
	// The label value that stands in for an unknown reason.
	reasonOther: true,
	// Reasons of the ApprovalRequired, Ready, SourceReady and TalosCluster conditions.
	"ApprovalRequired": true, "Suspended": true, "WaitingForRollout": true,
	"ArtifactReady": true, "ArtifactNotReady": true, "FetchFailed": true, "TalosClientFailed": true,
	"TalosSecretsUnavailable": true,
	"Valid":                   true, "TalosconfigInvalid": true, "KubeconfigInvalid": true,
}

var reasonIdent = regexp.MustCompile(`^[Rr]eason[A-Z]`)

// reasonConstants returns the string constants named Reason… or reason… in
// the non-test files of dir.
func reasonConstants(t *testing.T, dir string) map[string]string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	require.NoError(t, err)
	out := map[string]string{}
	fset := token.NewFileSet()
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, f, nil, 0)
		require.NoError(t, err)
		for _, decl := range file.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			for _, spec := range gd.Specs {
				vs := spec.(*ast.ValueSpec)
				for i, name := range vs.Names {
					if !reasonIdent.MatchString(name.Name) || i >= len(vs.Values) {
						continue
					}
					lit, ok := vs.Values[i].(*ast.BasicLit)
					if !ok || lit.Kind != token.STRING {
						continue
					}
					v, err := strconv.Unquote(lit.Value)
					require.NoError(t, err)
					out[name.Name] = v
				}
			}
		}
	}
	return out
}

// A reason added to the code must be classified, so a new pause is never
// reported as Other by accident.
func TestEveryReasonIsClassifiedForTheStalledMetric(t *testing.T) {
	for _, dir := range []string{".", "../rollout"} {
		for name, v := range reasonConstants(t, dir) {
			assert.True(t, stallReasons[v] || notStallReasons[v],
				"%s = %q in %s is neither in stallReasons nor in notStallReasons", name, v, dir)
			assert.False(t, stallReasons[v] && notStallReasons[v], "%q is classified twice", v)
		}
	}
}

func TestMetricsDocListsEveryStallReason(t *testing.T) {
	doc, err := os.ReadFile("../../docs/metrics.md")
	require.NoError(t, err)
	_, section, ok := strings.Cut(string(doc), "### 3.1. Stall reasons")
	require.True(t, ok)
	section, _, _ = strings.Cut(section, "\n## ")
	for r := range stallReasons {
		assert.Contains(t, section, "`"+r+"`")
	}
}
