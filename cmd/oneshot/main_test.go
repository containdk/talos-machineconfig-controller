package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/containdk/talos-machineconfig-controller/internal/oneshot"
	"github.com/containdk/talos-machineconfig-controller/internal/talos/fake"
)

func TestExitCode(t *testing.T) {
	for want, errs := range map[int][]error{
		0:                    {nil, flag.ErrHelp},
		exitFailed:           {errors.New("x")},
		exitUsage:            {fmt.Errorf("%w: x", errUsage)},
		exitAwaitingApproval: {fmt.Errorf("%w: x", oneshot.ErrAwaitingApproval)},
	} {
		for _, err := range errs {
			assert.Equal(t, want, exitCode(err), "%v", err)
		}
	}
}

func TestUsage(t *testing.T) {
	all := []string{"--cluster-name", "a", "--config-dir", "a", "--talosconfig", "a", "--talos-secrets", "a", "--state", "a"}
	for name, args := range map[string][]string{
		"no command":        nil,
		"unknown command":   {"destroy"},
		"missing flags":     {"plan", "--cluster-name", "a"},
		"unknown flag":      {"plan", "--nonsense"},
		"argument":          append(append([]string{"plan"}, all...), "extra"),
		"approve in a plan": append(append([]string{"plan"}, all...), "--approve", "x"),
	} {
		err := run(t.Context(), args, io.Discard, io.Discard, fake.New())
		require.ErrorIs(t, err, errUsage, name)
	}
	require.ErrorIs(t, run(t.Context(), []string{"apply", "-h"}, io.Discard, io.Discard, fake.New()), flag.ErrHelp)

	o, timeout, err := parseFlags("apply", append(all, "--approve", "sha256:x", "--resume"), io.Discard)
	require.NoError(t, err)
	assert.Equal(t, "sha256:x", o.Approval)
	assert.True(t, o.Resume)
	assert.Positive(t, timeout)
	assert.Positive(t, o.HealthTimeout)
}
