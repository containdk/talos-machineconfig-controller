package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/neticdk/go-stdlib/assert"
	"github.com/neticdk/go-stdlib/require"
	"github.com/siderolabs/talos/pkg/machinery/constants"

	"github.com/containdk/talos-machineconfig-controller/pkg/machineconfig"
)

func args(input, output string) []string {
	return []string{
		"--input-dir", input,
		"--output-dir", output,
		"--cluster-name", "test",
		"--endpoint", "https://10.0.0.10:6443",
		"--talos-version", "v1.14",
		"--kubernetes-version", constants.DefaultKubernetesVersion,
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path) // #nosec G304 -- test fixture
	require.NoError(t, err)
	return string(b)
}

func TestRunWritesTheTokenizedTree(t *testing.T) {
	out := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(out, "removed-node"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(out, "removed-node", "node.yaml"), []byte("x"), 0o600))

	var stderr bytes.Buffer
	require.NoError(t, run(args("testdata/input", out), &stderr))

	entries, err := os.ReadDir(out)
	require.NoError(t, err)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	assert.Equal(t, []string{"cp1", "w1"}, names)

	for _, n := range names {
		assert.Equal(t, readFile(t, filepath.Join("testdata/input", n, "node.yaml")), readFile(t, filepath.Join(out, n, "node.yaml")))
	}
	cp1 := readFile(t, filepath.Join(out, "cp1", "machineconfig.yaml"))
	assert.Contains(t, cp1, "key: ${talos-secret:certs.os.key}")
	assert.Contains(t, cp1, "TOKEN=${bootstrap-secret:ext.token}")
	assert.Contains(t, cp1, "hostname: cp1-last-wins")
	assert.Contains(t, cp1, "- cp1.example.net")
	assert.NotContains(t, cp1, "PRIVATE KEY")
	w1 := readFile(t, filepath.Join(out, "w1", "machineconfig.yaml"))
	assert.Contains(t, w1, "type: worker")

	nodes, err := machineconfig.LoadDir(os.DirFS(out), ".")
	require.NoError(t, err)
	assert.Len(t, nodes, 2)

	// A second run with the same inputs changes nothing.
	again := t.TempDir()
	require.NoError(t, run(args("testdata/input", again), &stderr))
	for _, n := range names {
		assert.Equal(t, readFile(t, filepath.Join(out, n, "machineconfig.yaml")), readFile(t, filepath.Join(again, n, "machineconfig.yaml")))
	}
}

func TestRunFails(t *testing.T) {
	tests := []struct {
		name    string
		files   map[string]string
		args    func(in, out string) []string
		wantErr string
	}{
		{
			name:    "missing flag",
			args:    func(in, out string) []string { return []string{"--input-dir", in, "--output-dir", out} },
			wantErr: "missing --cluster-name",
		},
		{
			name:    "missing input directory",
			args:    func(_, out string) []string { return args("does-not-exist", out) },
			wantErr: "reading the input directory",
		},
		{
			name:    "node.yaml names another node",
			files:   map[string]string{"a/node.yaml": "name: b\nrole: worker\naddress: 10.0.0.1\n", "a/10.yaml": "machine: {}\n"},
			wantErr: `node a: node.yaml names node "b"`,
		},
		{
			name:    "no node.yaml",
			files:   map[string]string{"a/10.yaml": "machine: {}\n"},
			wantErr: "node a: reading node.yaml",
		},
		{
			name:    "no patches",
			files:   map[string]string{"a/node.yaml": "name: a\nrole: worker\naddress: 10.0.0.1\n"},
			wantErr: "node a: no patch files",
		},
		{
			name:    "patch that does not validate",
			files:   map[string]string{"a/node.yaml": "name: a\nrole: worker\naddress: 10.0.0.1\n", "a/10.yaml": "machine:\n  type: nonsense\n"},
			wantErr: "node a: validating",
		},
		{
			name: "duplicate address",
			files: map[string]string{
				"a/node.yaml": "name: a\nrole: worker\naddress: 10.0.0.1\n", "a/10.yaml": "machine: {}\n",
				"b/node.yaml": "name: b\nrole: worker\naddress: 10.0.0.1\n", "b/10.yaml": "machine: {}\n",
			},
			wantErr: "share address 10.0.0.1",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in, out := t.TempDir(), t.TempDir()
			for p, c := range tt.files {
				require.NoError(t, os.MkdirAll(filepath.Join(in, filepath.Dir(p)), 0o750))
				require.NoError(t, os.WriteFile(filepath.Join(in, p), []byte(c), 0o600))
			}
			// Output from an earlier run must survive a failed one.
			require.NoError(t, os.MkdirAll(filepath.Join(out, "old"), 0o750))
			a := args(in, out)
			if tt.args != nil {
				a = tt.args(in, out)
			}
			err := run(a, &bytes.Buffer{})
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
			_, statErr := os.Stat(filepath.Join(out, "old"))
			assert.NoError(t, statErr)
		})
	}
}
