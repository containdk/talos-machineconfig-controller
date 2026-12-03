package machineconfig

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v4"
)

const testSecretValue = "plain-token-value"

// tokenizedFor is a worker configuration in a contract's layout, tokenized.
func tokenizedFor(t *testing.T, contract string) string {
	t.Helper()
	composed, err := Compose(composeOpts(RoleWorker, contract, testRealBundle(t), testPatchesResolved(t)))
	require.NoError(t, err)
	tokenized, err := Tokenize(composed)
	require.NoError(t, err)
	return string(tokenized)
}

func resolve(t *testing.T, tokenized string) error {
	t.Helper()
	_, err := Resolve([]byte(tokenized), Secrets{TalosSecrets: testRealBundle(t), BootstrapSecrets: testBootstrapSecrets})
	return err
}

// assertNoValues fails when err quotes a bootstrap secret or any value of the
// secrets bundle.
func assertNoValues(t *testing.T, err error) {
	t.Helper()
	msg := err.Error()
	assert.NotContains(t, msg, testSecretValue)
	assert.NotContains(t, msg, "s3cr3t")
	for path, v := range bundleLeaves(t, testRealBundle(t)) {
		if len(v) >= minValueSubstring {
			assert.NotContains(t, msg, v, "value of %s", path)
		}
	}
}

func TestResolveNamesTheDocumentAndField(t *testing.T) {
	selector := "    diskSelector:\n        match: disk.dev_path == \"/dev/sda\"\n"
	base := tokenizedFor(t, "v1.14")
	require.Contains(t, base, selector)

	err := resolve(t, strings.Replace(base, selector, "", 1))

	require.ErrorIs(t, err, ErrResolvedInvalid)
	assert.Contains(t, err.Error(), "UnattendedInstallConfig: provisioning.diskSelector.match is required")
	assert.NotContains(t, err.Error(), "check the bootstrap secrets", "nothing was hidden")
	assertNoValues(t, err)
}

func TestResolveHidesAQuotedSecret(t *testing.T) {
	// The legacy layout keeps the DNS domain in the v1alpha1 document, whose
	// validator quotes it.
	base := tokenizedFor(t, "v1.12")
	require.Contains(t, base, "dnsDomain: cluster.local")

	err := resolve(t, strings.Replace(base, "dnsDomain: cluster.local", "dnsDomain: ${bootstrap-secret:ext.token}..invalid", 1))

	require.ErrorIs(t, err, ErrResolvedInvalid)
	assert.Contains(t, err.Error(), "is not a valid DNS name")
	assert.Contains(t, err.Error(), "ext.token", "the substituted secret is named as the place to look")
	assertNoValues(t, err)
}

func TestResolveHidesASecretInAnExpression(t *testing.T) {
	base := tokenizedFor(t, "v1.14")
	match := `match: disk.dev_path == "/dev/sda"`
	require.Contains(t, base, match)

	err := resolve(t, strings.Replace(base, match, "match: disk.serial == ${bootstrap-secret:ext.token} &&", 1))

	require.Error(t, err)
	assertNoValues(t, err)
}

func TestValidationProblems(t *testing.T) {
	docs := testDocs(t, `machine:
  token: `+testSecretValue+`
  type: worker
---
kind: UserVolumeConfig
name: data
`)
	tests := []struct {
		name       string
		err        error
		want       []string
		wantHidden bool
	}{
		{
			name: "field rules of several documents",
			err: errors.Join(
				fmt.Errorf("v1alpha1.Config: %w", errors.Join(
					errors.New("machine.install.disk is required"),
					fmt.Errorf("install disk selector is invalid: %w", errors.Join(errors.New("size is required"), errors.New("model is required"))),
				)),
				fmt.Errorf("UserVolumeConfig/data: %w", errors.New("provisioning.maxSize must be set")),
			),
			want: []string{
				"v1alpha1.Config: machine.install.disk is required",
				"v1alpha1.Config: install disk selector is invalid: size is required",
				"v1alpha1.Config: install disk selector is invalid: model is required",
				"UserVolumeConfig: provisioning.maxSize must be set",
			},
		},
		{
			name:       "a quoted value is replaced",
			err:        fmt.Errorf("v1alpha1.Config: %w", fmt.Errorf("%q is not a valid DNS name", testSecretValue+`"\"x`)),
			want:       []string{`v1alpha1.Config: "..." is not a valid DNS name`},
			wantHidden: true,
		},
		{
			name: "an unquoted value withholds the message",
			err:  fmt.Errorf("v1alpha1.Config: %w", fmt.Errorf("token %s is invalid", testSecretValue)),
			want: []string{
				"v1alpha1.Config: a field fails validation; the message quotes a configuration value and is withheld",
			},
			wantHidden: true,
		},
		{
			name: "a value glued to other text withholds the message",
			err:  fmt.Errorf("v1alpha1.Config: %w", fmt.Errorf("token=%s/x is invalid", testSecretValue)),
			want: []string{
				"v1alpha1.Config: a field fails validation; the message quotes a configuration value and is withheld",
			},
			wantHidden: true,
		},
		{
			name: "a check across documents has no kind",
			err:  errors.Join(fmt.Errorf("conflict with %s", testSecretValue), errors.New("KubeSpan requires cluster discovery to be enabled")),
			want: []string{
				"a check across documents fails; the message quotes a configuration value and is withheld",
				"KubeSpan requires cluster discovery to be enabled",
			},
			wantHidden: true,
		},
		{
			name: "only the first line is kept",
			err:  fmt.Errorf("UnattendedInstallConfig: %w", errors.New("provisioning.diskSelector.match: syntax error\n | disk.serial == "+testSecretValue)),
			want: []string{"UnattendedInstallConfig: provisioning.diskSelector.match: syntax error"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, hidden := validationProblems(tt.err, docs)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.wantHidden, hidden)
			for _, p := range got {
				assert.NotContains(t, p, testSecretValue)
			}
		})
	}
}

func TestValidationProblemsAreBounded(t *testing.T) {
	var errs []error
	for i := range 8 {
		errs = append(errs, fmt.Errorf("field%d is required", i))
	}

	got, _ := validationProblems(fmt.Errorf("v1alpha1.Config: %w", errors.Join(errs...)), nil)

	require.Len(t, got, maxValidationProblems+1)
	assert.Equal(t, "and 3 more", got[maxValidationProblems])
}

func testDocs(t *testing.T, s string) []*yaml.Node {
	t.Helper()
	docs, err := decodeDocs([]byte(s))
	require.NoError(t, err)
	return docs
}
