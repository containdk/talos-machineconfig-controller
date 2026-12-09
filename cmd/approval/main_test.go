package main

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
)

const digest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"

func set(phase v1alpha1.RolloutPhase) *v1alpha1.MachineConfigSet {
	return &v1alpha1.MachineConfigSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: "talos-system", Name: "workload"},
		Spec:       v1alpha1.MachineConfigSetSpec{ClusterRef: v1alpha1.LocalObjectReference{Name: "management"}},
		Status: v1alpha1.MachineConfigSetStatus{
			Rollout: &v1alpha1.RolloutStatus{Digest: digest, Phase: phase},
		},
	}
}

func loader(s *v1alpha1.MachineConfigSet, got *options) setLoader {
	return func(_ context.Context, o options) (*v1alpha1.MachineConfigSet, error) {
		*got = o
		return s, nil
	}
}

func fixedNow() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC) }

func TestRunPrintsConductorPatch(t *testing.T) {
	var stdout, stderr bytes.Buffer
	var got options
	code := run(context.Background(), []string{"-n", "talos-system", "workload", "--format", "conductor-patch"},
		&stdout, &stderr, loader(set(v1alpha1.RolloutAwaitingApproval), &got), fixedNow)
	require.Equal(t, 0, code, stderr.String())
	assert.Equal(t, "talos-system", got.namespace)
	assert.Equal(t, "workload", got.name)
	assert.Equal(t, `[{"op":"add","path":"/clusters/management/spec/values/local/clusterType/talosConfig/approvedReboot","value":{"digest":"`+digest+`","id":"20260102T030405Z"}}]`+"\n", stdout.String())
	assert.Contains(t, stderr.String(), "Rollout digest:   "+digest)
}

func TestRunPrintsApprovalWithID(t *testing.T) {
	var stdout, stderr bytes.Buffer
	var got options
	code := run(context.Background(), []string{"workload", "--id", "change-7", "--cluster", "ignored"},
		&stdout, &stderr, loader(set(v1alpha1.RolloutAwaitingApproval), &got), fixedNow)
	require.Equal(t, 0, code, stderr.String())
	assert.Equal(t, "approvedReboot:\n  digest: "+digest+"\n  id: change-7\n", stdout.String())
}

func TestRunNothingToApprove(t *testing.T) {
	var stdout, stderr bytes.Buffer
	var got options
	code := run(context.Background(), []string{"workload"}, &stdout, &stderr, loader(set(v1alpha1.RolloutCompleted), &got), fixedNow)
	assert.Equal(t, exitNothing, code)
	assert.Empty(t, stdout.String())
	assert.Contains(t, stderr.String(), "nothing to approve: rollout "+digest+" is Completed")
}

func TestRunErrors(t *testing.T) {
	failing := func(context.Context, options) (*v1alpha1.MachineConfigSet, error) {
		return nil, errors.New("forbidden")
	}
	for name, args := range map[string][]string{
		"no name":            {},
		"two names":          {"a", "b"},
		"unknown format":     {"a", "--format", "toml"},
		"json patch no path": {"a", "--format", "json-patch"},
		"load fails":         {"a"},
	} {
		t.Run(name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			assert.Equal(t, exitError, run(context.Background(), args, &stdout, &stderr, failing, fixedNow))
			assert.Empty(t, stdout.String())
		})
	}
}
