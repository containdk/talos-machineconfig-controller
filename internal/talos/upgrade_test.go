package talos

import (
	"context"
	"errors"
	"io"
	"testing"

	machineapi "github.com/siderolabs/talos/pkg/machinery/api/machine"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func upgradeMessage(msg string) *machineapi.LifecycleServiceUpgradeResponse {
	return &machineapi.LifecycleServiceUpgradeResponse{Progress: &machineapi.LifecycleServiceInstallProgress{
		Response: &machineapi.LifecycleServiceInstallProgress_Message{Message: msg},
	}}
}

func upgradeExit(code int32) *machineapi.LifecycleServiceUpgradeResponse {
	return &machineapi.LifecycleServiceUpgradeResponse{Progress: &machineapi.LifecycleServiceInstallProgress{
		Response: &machineapi.LifecycleServiceInstallProgress_ExitCode{ExitCode: code},
	}}
}

// stream returns a recv function that yields the responses, then err.
func stream[T any](err error, resps ...T) func() (T, error) {
	return func() (T, error) {
		var zero T
		if len(resps) == 0 {
			return zero, err
		}
		r := resps[0]
		resps = resps[1:]
		return r, nil
	}
}

func TestUpgradeResult(t *testing.T) {
	tests := []struct {
		name       string
		recv       func() (*machineapi.LifecycleServiceUpgradeResponse, error)
		wantErr    string
		wantFailed bool
	}{
		{
			name: "exit code zero",
			recv: stream(io.EOF, upgradeMessage("pulling"), upgradeMessage("installing"), upgradeExit(0)),
		},
		{
			name:       "a non-zero exit code is a failed install, with the last progress line",
			recv:       stream(io.EOF, upgradeMessage("writing \"/dev/vda\"\nsecond line"), upgradeExit(1)),
			wantErr:    `installer exited with code 1; last progress: writing "..."`,
			wantFailed: true,
		},
		{
			name:    "a stream that ends without an exit code is not a failed install",
			recv:    stream(io.EOF, upgradeMessage("installing")),
			wantErr: "without an exit code",
		},
		{
			name:    "a broken stream",
			recv:    stream(status.Error(codes.Unavailable, "connection reset"), upgradeMessage("installing")),
			wantErr: "connection reset",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := upgradeResult(tt.recv, func(string) {})
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
			assert.Equal(t, tt.wantFailed, errors.Is(err, ErrUpgradeFailed))
		})
	}
}

func TestUpgradeErrorKeepsErrUpgradeFailedThroughWrapError(t *testing.T) {
	err := wrapError("10.0.0.1", "upgrade", &upgradeError{code: 2})
	require.ErrorIs(t, err, ErrUpgradeFailed)
	assert.Equal(t, "node 10.0.0.1: upgrade: installer exited with code 2", err.Error())

	// The other failures stay retryable.
	err = wrapError("10.0.0.1", "upgrade", status.Error(codes.FailedPrecondition, "another installation/upgrade is already in progress"))
	assert.NotErrorIs(t, err, ErrUpgradeFailed)
}

func TestPullResult(t *testing.T) {
	name := &machineapi.ImageServicePullResponse{Response: &machineapi.ImageServicePullResponse_Name{Name: "ghcr.io/siderolabs/installer:v1.14.7"}}
	progress := &machineapi.ImageServicePullResponse{Response: &machineapi.ImageServicePullResponse_PullProgress{}}

	none := func(string) {}
	require.NoError(t, pullResult(stream(io.EOF, progress, name), none))
	assert.ErrorContains(t, pullResult(stream(io.EOF, progress), none), "without the pulled image name")
	assert.ErrorContains(t, pullResult(stream(status.Error(codes.NotFound, "manifest unknown"), progress), none), "manifest unknown")
}

func TestPullResultReportsBytesAcrossLayers(t *testing.T) {
	layer := func(id string, offset, total int64) *machineapi.ImageServicePullResponse {
		return &machineapi.ImageServicePullResponse{Response: &machineapi.ImageServicePullResponse_PullProgress{
			PullProgress: &machineapi.ImageServicePullProgress{LayerId: id, Progress: &machineapi.ImageServicePullLayerProgress{Offset: offset, Total: total}},
		}}
	}
	name := &machineapi.ImageServicePullResponse{Response: &machineapi.ImageServicePullResponse_Name{Name: "installer"}}
	var got []string
	require.NoError(t, pullResult(stream(io.EOF, layer("a", 1<<20, 4<<20), layer("b", 0, 2<<20), layer("a", 4<<20, 4<<20), name),
		func(line string) { got = append(got, line) }))
	assert.Equal(t, []string{
		"pulled 1 of 4 MiB in 1 layers",
		"pulled 1 of 6 MiB in 2 layers",
		"pulled 4 of 6 MiB in 2 layers",
	}, got)
}

func TestUpgradeResultReportsSanitizedProgress(t *testing.T) {
	var got []string
	require.NoError(t, upgradeResult(stream(io.EOF, upgradeMessage("writing \"/dev/vda\"\nsecond line"), upgradeMessage("done"), upgradeExit(0)),
		func(line string) { got = append(got, line) }))
	assert.Equal(t, []string{`writing "..."`, "done"}, got)
}

func TestWithProgress(t *testing.T) {
	var got string
	ctx := WithProgress(context.Background(), func(line string) { got = line })
	progressFrom(ctx)("installing")
	assert.Equal(t, "installing", got)
	assert.NotPanics(t, func() { progressFrom(context.Background())("ignored") })
}
