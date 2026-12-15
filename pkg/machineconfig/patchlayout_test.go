package machineconfig

import (
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func clusterYAML() string {
	return "name: " + testCluster + "\nendpoint: " + testEndpoint + "\ntalosVersion: v1.14\nkubernetesVersion: " + testKubernetesVersion + "\n"
}

func patchLayout() fstest.MapFS {
	return fstest.MapFS{
		"c/cluster.yaml":         {Data: []byte(clusterYAML())},
		"c/cp1/node.yaml":        {Data: []byte("name: cp1\nrole: controlplane\naddress: 10.0.0.11\n")},
		"c/cp1/05-sans.yaml":     {Data: []byte("machine:\n  certSANs:\n    - cp1.example.net\n")},
		"c/cp1/10-hostname.yaml": {Data: []byte("apiVersion: v1alpha1\nkind: HostnameConfig\nhostname: cp1\nauto: off\n")},
		"c/cp1/30-hostname.yaml": {Data: []byte("apiVersion: v1alpha1\nkind: HostnameConfig\nhostname: cp1-last-wins\n")},
		"c/cp1/notes.txt":        {Data: []byte("not a patch")},
		"c/w1/node.yaml":         {Data: []byte("name: w1\nrole: worker\naddress: 10.0.0.21\n")},
		"c/w1/10-hostname.yaml":  {Data: []byte("apiVersion: v1alpha1\nkind: HostnameConfig\nhostname: w1\nauto: off\n")},
		"c/docs/README.md":       {Data: []byte("not a node")},
	}
}

func TestLoadDirPatchLayoutEqualsComposedLayout(t *testing.T) {
	fsys := patchLayout()
	fromPatches, err := LoadDir(fsys, "c")
	require.NoError(t, err)
	require.Len(t, fromPatches, 2)
	assert.Equal(t, "cp1", fromPatches[0].Node.Name)
	assert.Equal(t, "w1", fromPatches[1].Node.Name)

	cp1 := string(fromPatches[0].Tokenized)
	assert.Contains(t, cp1, "key: ${talos-secret:certs.os.key}")
	assert.Contains(t, cp1, "hostname: cp1-last-wins")
	assert.Contains(t, cp1, "- cp1.example.net")
	assert.NotContains(t, cp1, "PRIVATE KEY")
	assert.Contains(t, string(fromPatches[1].Tokenized), "type: worker")

	// What compose writes from the same patches loads to the same result.
	composed := fstest.MapFS{}
	for _, n := range fromPatches {
		patches, err := ReadPatches(fsys, "c/"+n.Node.Name)
		require.NoError(t, err)
		cfg, err := ComposeNode(Cluster{Name: testCluster, Endpoint: testEndpoint, TalosVersion: "v1.14", KubernetesVersion: testKubernetesVersion}, n.Node, patches)
		require.NoError(t, err)
		composed["c/"+n.Node.Name+"/"+MachineConfigFile] = &fstest.MapFile{Data: cfg}
		composed["c/"+n.Node.Name+"/"+NodeFile] = fsys["c/"+n.Node.Name+"/"+NodeFile]
	}
	fromComposed, err := LoadDir(composed, "c")
	require.NoError(t, err)
	assert.Equal(t, fromComposed, fromPatches)

	again, err := LoadDir(fsys, "c")
	require.NoError(t, err)
	assert.Equal(t, fromPatches, again)
}

func TestLoadDirPatchLayoutFails(t *testing.T) {
	tests := []struct {
		name    string
		change  func(fstest.MapFS)
		wantErr string
	}{
		{
			name:    "cluster.yaml misses a field",
			change:  func(f fstest.MapFS) { f["c/cluster.yaml"] = &fstest.MapFile{Data: []byte("name: test\n")} },
			wantErr: "endpoint is empty",
		},
		{
			name: "cluster.yaml has an unknown field",
			change: func(f fstest.MapFS) {
				f["c/cluster.yaml"] = &fstest.MapFile{Data: []byte(clusterYAML() + "vip: 10.0.0.10\n")}
			},
			wantErr: "parsing cluster.yaml",
		},
		{
			name:    "machineconfig.yaml beside the patches",
			change:  func(f fstest.MapFS) { f["c/w1/machineconfig.yaml"] = &fstest.MapFile{Data: []byte("x")} },
			wantErr: "c/w1 has machineconfig.yaml beside node.yaml",
		},
		{
			name:    "node without patches",
			change:  func(f fstest.MapFS) { delete(f, "c/w1/10-hostname.yaml") },
			wantErr: "no patch files in c/w1",
		},
		{
			name: "node.yaml names another node",
			change: func(f fstest.MapFS) {
				f["c/w1/node.yaml"] = &fstest.MapFile{Data: []byte("name: w2\nrole: worker\naddress: 10.0.0.21\n")}
			},
			wantErr: `names node "w2"`,
		},
		{
			name: "duplicate address",
			change: func(f fstest.MapFS) {
				f["c/w1/node.yaml"] = &fstest.MapFile{Data: []byte("name: w1\nrole: worker\naddress: 10.0.0.11\n")}
			},
			wantErr: "share address 10.0.0.11",
		},
		{
			name: "patch that does not validate",
			change: func(f fstest.MapFS) {
				f["c/w1/30-bad.yaml"] = &fstest.MapFile{Data: []byte("machine:\n  type: nonsense\n")}
			},
			wantErr: "c/w1: composing",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fsys := patchLayout()
			tt.change(fsys)
			_, err := LoadDir(fsys, "c")
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}
