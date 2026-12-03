package kubeupgrade

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/siderolabs/talos/pkg/machinery/config/encoder"
	"github.com/siderolabs/talos/pkg/machinery/config/generate"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"github.com/siderolabs/talos/pkg/machinery/config/machine"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
	"github.com/containdk/talos-machineconfig-controller/internal/diff"
	"github.com/containdk/talos-machineconfig-controller/internal/rollout"
	"github.com/containdk/talos-machineconfig-controller/pkg/machineconfig"
)

// controlPlane generates a control-plane configuration for a Kubernetes
// version, with the same secrets every time.
func controlPlane(t *testing.T, bundle *secrets.Bundle, version string) []byte {
	t.Helper()
	in, err := generate.NewInput("test", "https://192.0.2.1:6443", version, generate.WithSecretsBundle(bundle))
	require.NoError(t, err)
	p, err := in.Config(machine.TypeControlPlane)
	require.NoError(t, err)
	out, err := p.EncodeBytes(encoder.WithComments(encoder.CommentsDisabled))
	require.NoError(t, err)
	return out
}

func bundle(t *testing.T) *secrets.Bundle {
	t.Helper()
	b, err := secrets.NewBundle(secrets.NewFixedClock(time.Now()), config.TalosVersionCurrent)
	require.NoError(t, err)
	return b
}

func versions(t *testing.T, cfg []byte) machineconfig.KubernetesVersions {
	t.Helper()
	kv, err := machineconfig.ReadKubernetesVersions(cfg)
	require.NoError(t, err)
	return kv
}

func paths(t *testing.T, desired, actual []byte) []string {
	t.Helper()
	res, err := diff.Compare(desired, actual)
	require.NoError(t, err)
	var out []string
	for _, c := range res.Changes {
		out = append(out, c.Path)
	}
	return out
}

func TestIntermediateMovesOnlyTheStepsComponents(t *testing.T) {
	b := bundle(t)
	active := controlPlane(t, b, "1.35.0")
	// Another change beside the version, which no step may carry.
	desired := bytes.Replace(controlPlane(t, b, "1.36.0"), []byte("clusterName: test"), []byte("clusterName: other"), 1)
	require.Equal(t, machineconfig.KubernetesVersions{Kubelet: "v1.35.0", APIServer: "v1.35.0", ControllerManager: "v1.35.0", Scheduler: "v1.35.0"}, versions(t, active))

	tests := []struct {
		step v1alpha1.KubernetesStep
		want machineconfig.KubernetesVersions
	}{
		{step: "APIServer", want: machineconfig.KubernetesVersions{Kubelet: "v1.35.0", APIServer: "v1.36.0", ControllerManager: "v1.35.0", Scheduler: "v1.35.0"}},
		{step: "ControllerManagerScheduler", want: machineconfig.KubernetesVersions{Kubelet: "v1.35.0", APIServer: "v1.36.0", ControllerManager: "v1.36.0", Scheduler: "v1.36.0"}},
		{step: "Kubelet", want: machineconfig.KubernetesVersions{Kubelet: "v1.36.0", APIServer: "v1.36.0", ControllerManager: "v1.36.0", Scheduler: "v1.36.0"}},
	}
	for _, tt := range tests {
		t.Run(string(tt.step), func(t *testing.T) {
			got, err := Intermediate(active, desired, rollout.StepComponents(tt.step))
			require.NoError(t, err)
			assert.Equal(t, tt.want, versions(t, got))

			_, err = configloader.NewFromBytes(got)
			require.NoError(t, err, "Talos loads the intermediate configuration")

			res, err := diff.Compare(got, active)
			require.NoError(t, err)
			for _, c := range res.Changes {
				assert.Equal(t, diff.KubernetesVersion, c.Class, c.Path)
			}
			assert.NotContains(t, paths(t, got, active), "cluster.clusterName", "the step carries no other change")

			again, err := Intermediate(got, desired, rollout.StepComponents(tt.step))
			require.NoError(t, err)
			assert.Empty(t, paths(t, again, got), "building from the intermediate configuration gives it back")
		})
	}
}

func TestIntermediateWithoutComponentsIsTheActiveConfiguration(t *testing.T) {
	b := bundle(t)
	active := controlPlane(t, b, "1.35.0")
	got, err := Intermediate(active, controlPlane(t, b, "1.36.0"), nil)
	require.NoError(t, err)
	assert.Empty(t, paths(t, got, active))
}

func TestIntermediatePlacesImages(t *testing.T) {
	const v1alpha1Doc = "version: v1alpha1\nmachine:\n    type: controlplane\n"
	kubeletDoc := func(extra string) string {
		return "---\napiVersion: v1alpha1\nkind: KubeletConfig\n" + extra
	}
	tests := []struct {
		name       string
		active     string
		desired    string
		components []string
		want       machineconfig.KubernetesVersions
		wantErr    error
	}{
		{
			name:       "an image in the component document",
			active:     v1alpha1Doc + kubeletDoc("image: ghcr.io/siderolabs/kubelet:v1.35.0\n"),
			desired:    v1alpha1Doc + kubeletDoc("image: ghcr.io/siderolabs/kubelet:v1.36.0\n"),
			components: []string{rollout.ComponentKubelet},
			want:       machineconfig.KubernetesVersions{Kubelet: "v1.36.0"},
		},
		{
			name:       "the active configuration names no image, so it is set where the desired one names it",
			active:     v1alpha1Doc,
			desired:    v1alpha1Doc + "cluster:\n    apiServer:\n        image: registry.k8s.io/kube-apiserver:v1.36.0\n",
			components: []string{rollout.ComponentAPIServer},
			want:       machineconfig.KubernetesVersions{APIServer: "v1.36.0"},
		},
		{
			name:       "an existing component document without an image",
			active:     v1alpha1Doc + kubeletDoc("clusterDNS: [10.96.0.10]\n"),
			desired:    v1alpha1Doc + kubeletDoc("image: ghcr.io/siderolabs/kubelet:v1.36.0\nclusterDNS: [10.96.0.10]\n"),
			components: []string{rollout.ComponentKubelet},
			want:       machineconfig.KubernetesVersions{Kubelet: "v1.36.0"},
		},
		{
			name:       "the node keeps the place it names the image in",
			active:     v1alpha1Doc + "    kubelet:\n        image: ghcr.io/siderolabs/kubelet:v1.35.0\n",
			desired:    v1alpha1Doc + kubeletDoc("image: ghcr.io/siderolabs/kubelet:v1.36.0\n"),
			components: []string{rollout.ComponentKubelet},
			want:       machineconfig.KubernetesVersions{Kubelet: "v1.36.0"},
		},
		{
			name:       "a desired configuration without an image changes nothing",
			active:     v1alpha1Doc + "    kubelet:\n        image: ghcr.io/siderolabs/kubelet:v1.35.0\n",
			desired:    v1alpha1Doc,
			components: []string{rollout.ComponentKubelet},
			want:       machineconfig.KubernetesVersions{Kubelet: "v1.35.0"},
		},
		{
			name:       "a component document the node lacks is not added",
			active:     v1alpha1Doc,
			desired:    v1alpha1Doc + kubeletDoc("image: ghcr.io/siderolabs/kubelet:v1.36.0\n"),
			components: []string{rollout.ComponentKubelet},
			wantErr:    ErrNoPlace,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Intermediate([]byte(tt.active), []byte(tt.desired), tt.components)
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, versions(t, got))
		})
	}
}

func TestIntermediateErrorsQuoteNoContent(t *testing.T) {
	const secret = "s3cr3t-value"
	_, err := Intermediate([]byte("machine: {token: "+secret+"\n  bad: [indent"), []byte("version: v1alpha1\n"), []string{rollout.ComponentKubelet})
	require.ErrorIs(t, err, ErrParse)
	assert.False(t, strings.Contains(err.Error(), secret))
}
