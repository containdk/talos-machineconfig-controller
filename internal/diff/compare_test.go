package diff

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/neticdk/go-stdlib/assert"
	"github.com/neticdk/go-stdlib/require"
	"github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/config/encoder"
	"github.com/siderolabs/talos/pkg/machinery/config/generate"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"github.com/siderolabs/talos/pkg/machinery/config/machine"
	"sigs.k8s.io/yaml"
)

const installImage = "factory.talos.dev/installer/secret-looking-value:v1.14.1"

func generated(t *testing.T, typ machine.Type) config.Provider {
	t.Helper()

	bundle, err := secrets.NewBundle(secrets.NewFixedClock(time.Now()), config.TalosVersionCurrent)
	require.NoError(t, err)

	in, err := generate.NewInput("test", "https://192.0.2.1:6443", "1.34.0",
		generate.WithSecretsBundle(bundle),
	)
	require.NoError(t, err)

	p, err := in.Config(typ)
	require.NoError(t, err)

	return p
}

func encode(t *testing.T, p config.Provider, flags encoder.CommentsFlags) []byte {
	t.Helper()

	out, err := p.EncodeBytes(encoder.WithComments(flags))
	require.NoError(t, err)

	return out
}

// machineField adds YAML under the v1alpha1 machine key. Text edits keep the
// deprecated v1alpha1 fields, which bob-generated configs still use, out of Go.
func machineField(t *testing.T, data []byte, field string) []byte {
	t.Helper()

	return replace(t, data, "machine:\n    type: worker\n", "machine:\n    type: worker\n"+field)
}

// reorder re-marshals every document with sorted keys, which differs from the
// Talos encoder's struct field order.
func reorder(t *testing.T, data []byte) []byte {
	t.Helper()

	var out [][]byte

	for doc := range bytes.SplitSeq(data, []byte("\n---\n")) {
		// The separator split takes the newline that ends a block scalar.
		var tree any
		require.NoError(t, yaml.Unmarshal(append(doc, '\n'), &tree))

		raw, err := yaml.Marshal(tree)
		require.NoError(t, err)

		out = append(out, raw)
	}

	return bytes.Join(out, []byte("---\n"))
}

func replace(t *testing.T, data []byte, old, replacement string) []byte {
	t.Helper()

	require.True(t, bytes.Contains(data, []byte(old)), "fixture lacks %q", old)

	return bytes.Replace(data, []byte(old), []byte(replacement), 1)
}

func removeDoc(t *testing.T, data []byte, kind string) []byte {
	t.Helper()

	docs := bytes.Split(data, []byte("\n---\n"))
	kept := docs[:0]

	for _, d := range docs {
		if !bytes.Contains(d, []byte("kind: "+kind+"\n")) {
			kept = append(kept, d)
		}
	}

	require.Equal(t, len(docs)-1, len(kept), "fixture lacks one %s", kind)

	return bytes.Join(kept, []byte("\n---\n"))
}

func TestCompare(t *testing.T) {
	worker := generated(t, machine.TypeWorker)
	controlPlane := generated(t, machine.TypeControlPlane)
	base := encode(t, worker, encoder.CommentsDisabled)
	cpBase := encode(t, controlPlane, encoder.CommentsDisabled)

	tests := []struct {
		name    string
		desired []byte
		actual  []byte
		want    []Change
	}{
		{
			name:    "identical",
			desired: base,
			actual:  base,
		},
		{
			name:    "comments and examples",
			desired: encode(t, worker, encoder.CommentsAll),
			actual:  base,
		},
		{
			name:    "reordered keys",
			desired: base,
			actual:  reorder(t, base),
		},
		{
			name:    "explicit empty values",
			desired: replace(t, base, "kind: KubeNodeConfig\n", "kind: KubeNodeConfig\nlabels: {}\n"),
			actual:  base,
		},
		{
			name:    "sysctl is live and hides its key",
			desired: machineField(t, base, "    sysctls:\n        net.ipv4.ip_forward: \"1\"\n"),
			actual:  base,
			want:    []Change{{Path: "machine.sysctls", Class: Live}},
		},
		{
			name:    "kubelet extraArgs is live",
			desired: replace(t, base, "kind: KubeletConfig\n", "kind: KubeletConfig\nextraArgs:\n    v: \"4\"\n"),
			actual:  base,
			want:    []Change{{Path: "KubeletConfig/extraArgs", Class: Live}},
		},
		{
			name:    "kernel module is reboot",
			desired: machineField(t, base, "    kernel:\n        modules:\n            - name: nvme_tcp\n"),
			actual:  base,
			want:    []Change{{Path: "machine.kernel.modules", Class: Reboot}},
		},
		{
			name:    "volume setting is reboot",
			desired: replace(t, base, "secure: true", "secure: false"),
			actual:  base,
			want:    []Change{{Path: "VolumeConfig[EPHEMERAL]/mount.secure", Class: Reboot}},
		},
		{
			name:    "install image is ignored",
			desired: machineField(t, base, "    install:\n        image: "+installImage+"\n"),
			actual:  machineField(t, base, "    install:\n        image: factory.talos.dev/installer/other:v1.14.0\n"),
			want:    []Change{{Path: "machine.install.image", Class: Ignored}},
		},
		{
			name:    "unknown path is reboot",
			desired: replace(t, base, "    features:\n", "    features:\n        rbac: true\n"),
			actual:  base,
			want:    []Change{{Path: "machine.features.rbac", Class: Reboot}},
		},
		{
			name:    "carve-out under a live prefix is reboot",
			desired: machineField(t, base, "    kubelet:\n        registerWithFQDN: true\n"),
			actual:  base,
			want:    []Change{{Path: "machine.kubelet.registerWithFQDN", Class: Reboot}},
		},
		{
			name:    "live document removed",
			desired: removeDoc(t, base, "HostnameConfig"),
			actual:  base,
			want:    []Change{{Path: "HostnameConfig", Class: Live}},
		},
		{
			name:    "reboot document removed",
			desired: base,
			actual:  removeDoc(t, base, "VolumeConfig"),
			want:    []Change{{Path: "VolumeConfig[EPHEMERAL]", Class: Reboot}},
		},
		{
			name: "document added",
			desired: append(append([]byte{}, base...),
				"---\napiVersion: v1alpha1\nkind: SysctlConfig\nparams:\n    vm.max_map_count: \"262144\"\n"...),
			actual: base,
			want:   []Change{{Path: "SysctlConfig", Class: Live}},
		},
		{
			name:    "document added with a reboot field",
			desired: removeDoc(t, base, "KubeNodeConfig"),
			actual:  replace(t, base, "kind: KubeNodeConfig\n", "kind: KubeNodeConfig\nregisterWithFQDN: true\n"),
			want:    []Change{{Path: "KubeNodeConfig", Class: Reboot}},
		},
		{
			name: "several documents at once",
			desired: replace(t,
				replace(t, cpBase, "kind: KubeletConfig\n", "kind: KubeletConfig\nextraArgs:\n    v: \"4\"\n"),
				"secure: true", "secure: false"),
			actual: cpBase,
			want: []Change{
				{Path: "KubeletConfig/extraArgs", Class: Live},
				{Path: "VolumeConfig[EPHEMERAL]/mount.secure", Class: Reboot},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Compare(tt.desired, tt.actual)
			require.NoError(t, err)

			assert.Equal(t, got.Changes, tt.want)
			assert.Equal(t, got.InSync(), len(tt.want) == 0)

			for _, c := range got.Changes {
				assert.False(t, strings.Contains(c.Path, "secret-looking-value"), "path %q leaks a value", c.Path)
				assert.False(t, strings.Contains(c.Path, "262144"), "path %q leaks a value", c.Path)
			}
		})
	}
}

func TestCompareParseError(t *testing.T) {
	valid := encode(t, generated(t, machine.TypeWorker), encoder.CommentsDisabled)
	leaky := []byte("version: v1alpha1\nmachine:\n  type: [secret-looking-value\n")

	tests := []struct {
		name    string
		desired []byte
		actual  []byte
	}{
		{name: "desired", desired: leaky, actual: valid},
		{name: "actual", desired: valid, actual: leaky},
		{name: "empty", desired: nil, actual: valid},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Compare(tt.desired, tt.actual)
			require.Error(t, err)
			assert.True(t, errors.Is(err, ErrParse))
			assert.False(t, strings.Contains(err.Error(), "secret-looking-value"))
		})
	}
}

func TestClassify(t *testing.T) {
	tests := []struct {
		kind string
		path string
		want Class
	}{
		{kind: "v1alpha1", path: "machine.install", want: Ignored},
		{kind: "v1alpha1", path: "machine.install.extraKernelArgs", want: Ignored},
		{kind: "v1alpha1", path: "machine.network.interfaces", want: Live},
		{kind: "v1alpha1", path: "machine.kubelet.extraArgs", want: Live},
		{kind: "v1alpha1", path: "machine.kubelet.skipNodeRegistration", want: Reboot},
		{kind: "v1alpha1", path: "cluster.apiServer.image", want: Live},
		{kind: "v1alpha1", path: "cluster.etcd.image", want: Reboot},
		{kind: "v1alpha1", path: "cluster.inlineManifests", want: Reboot},
		{kind: "v1alpha1", path: "machine.files", want: Reboot},
		{kind: "v1alpha1", path: "machine.networkFuture", want: Reboot},
		{kind: "v1alpha1", path: "machine.someFutureField", want: Reboot},
		{kind: "v1alpha1", path: "", want: Reboot},
		{kind: "LinkConfig", path: "mtu", want: Live},
		{kind: "LinkConfig", path: "", want: Live},
		{kind: "KubeNodeConfig", path: "labels", want: Live},
		{kind: "KubeNodeConfig", path: "registerWithFQDN", want: Reboot},
		{kind: "UserVolumeConfig", path: "provisioning.maxSize", want: Reboot},
		{kind: "UnattendedInstallConfig", path: "installer.image", want: Ignored},
		{kind: "FutureConfig", path: "anything", want: Reboot},
		{kind: "FutureConfig", path: "", want: Reboot},
	}

	for _, tt := range tests {
		t.Run(tt.kind+"/"+tt.path, func(t *testing.T) {
			assert.Equal(t, classify(tt.kind, tt.path), tt.want)
		})
	}
}

func TestResult(t *testing.T) {
	r := Result{Changes: []Change{
		{Path: "a", Class: Live},
		{Path: "b", Class: Reboot},
		{Path: "c", Class: Ignored},
		{Path: "d", Class: Reboot},
	}}

	assert.False(t, r.InSync())
	assert.True(t, r.RequiresReboot())
	assert.Equal(t, r.RebootPaths(1), []string{"b"})
	assert.Equal(t, r.RebootPaths(10), []string{"b", "d"})
	assert.True(t, Result{}.InSync())
	assert.False(t, Result{Changes: []Change{{Path: "a", Class: Live}}}.RequiresReboot())
}
