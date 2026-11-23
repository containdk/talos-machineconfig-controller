package machineconfig

import (
	"io/fs"
	"testing"
	"testing/fstest"

	"github.com/neticdk/go-stdlib/assert"
	"github.com/neticdk/go-stdlib/require"
)

func nodeYAML(name, role, address string) *fstest.MapFile {
	return &fstest.MapFile{Data: []byte("name: " + name + "\nrole: " + role + "\nzone: z1\naddress: " + address + "\n")}
}

var mcFile = &fstest.MapFile{Data: []byte("version: v1alpha1\n")}

func TestLoadDir(t *testing.T) {
	tests := []struct {
		name    string
		fs      fstest.MapFS
		want    []string
		wantErr string
	}{
		{
			name: "sorted nodes, stray files and empty directories ignored",
			fs: fstest.MapFS{
				"talos/b/node.yaml":          nodeYAML("b", "worker", "10.0.0.2"),
				"talos/b/machineconfig.yaml": mcFile,
				"talos/a/node.yaml":          nodeYAML("a", "controlplane", "10.0.0.1"),
				"talos/a/machineconfig.yaml": mcFile,
				"talos/README.md":            &fstest.MapFile{},
				"talos/empty/other.txt":      &fstest.MapFile{},
			},
			want: []string{"a", "b"},
		},
		{
			name: "no nodes",
			fs:   fstest.MapFS{"talos/README.md": &fstest.MapFile{}},
		},
		{
			name:    "node.yaml without machineconfig.yaml",
			fs:      fstest.MapFS{"talos/a/node.yaml": nodeYAML("a", "worker", "10.0.0.1")},
			wantErr: "no machineconfig.yaml",
		},
		{
			name:    "machineconfig.yaml without node.yaml",
			fs:      fstest.MapFS{"talos/a/machineconfig.yaml": mcFile},
			wantErr: "no node.yaml",
		},
		{
			name: "name differs from directory",
			fs: fstest.MapFS{
				"talos/a/node.yaml":          nodeYAML("b", "worker", "10.0.0.1"),
				"talos/a/machineconfig.yaml": mcFile,
			},
			wantErr: `names node "b"`,
		},
		{
			name: "duplicate address",
			fs: fstest.MapFS{
				"talos/a/node.yaml":          nodeYAML("a", "worker", "10.0.0.1"),
				"talos/a/machineconfig.yaml": mcFile,
				"talos/b/node.yaml":          nodeYAML("b", "worker", "10.0.0.1"),
				"talos/b/machineconfig.yaml": mcFile,
			},
			wantErr: "share address 10.0.0.1",
		},
		{
			name: "unknown role",
			fs: fstest.MapFS{
				"talos/a/node.yaml":          nodeYAML("a", "etcd", "10.0.0.1"),
				"talos/a/machineconfig.yaml": mcFile,
			},
			wantErr: `unknown role "etcd"`,
		},
		{
			name: "empty address",
			fs: fstest.MapFS{
				"talos/a/node.yaml":          nodeYAML("a", "worker", `""`),
				"talos/a/machineconfig.yaml": mcFile,
			},
			wantErr: "address is empty",
		},
		{
			name: "unknown field",
			fs: fstest.MapFS{
				"talos/a/node.yaml":          &fstest.MapFile{Data: []byte("name: a\nrole: worker\naddress: 10.0.0.1\nip: 1\n")},
				"talos/a/machineconfig.yaml": mcFile,
			},
			wantErr: "unknown field",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := LoadDir(tt.fs, "talos")
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			var names []string
			for _, n := range got {
				names = append(names, n.Node.Name)
				assert.Equal(t, string(mcFile.Data), string(n.Tokenized))
			}
			assert.Equal(t, tt.want, names)
		})
	}
}

func TestLoadDirMissingDirectory(t *testing.T) {
	_, err := LoadDir(fstest.MapFS{}, "talos")
	require.ErrorIs(t, err, fs.ErrNotExist)
}
