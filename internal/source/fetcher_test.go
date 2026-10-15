package source

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/fluxcd/pkg/apis/meta"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	"github.com/neticdk/go-stdlib/assert"
	"github.com/neticdk/go-stdlib/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
)

type entry struct {
	name     string
	typeflag byte
	body     string
	link     string
}

func reg(name, body string) entry { return entry{name: name, typeflag: tar.TypeReg, body: body} }

func tarGz(t *testing.T, entries ...entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		hdr := &tar.Header{Name: e.name, Typeflag: e.typeflag, Mode: 0o644, Linkname: e.link}
		if e.typeflag == tar.TypeReg {
			hdr.Size = int64(len(e.body))
		}
		require.NoError(t, tw.WriteHeader(hdr))
		if e.typeflag == tar.TypeReg {
			_, err := tw.Write([]byte(e.body))
			require.NoError(t, err)
		}
	}
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
	return buf.Bytes()
}

func sha(b []byte) string {
	s := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(s[:])
}

func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(s))
	require.NoError(t, sourcev1.AddToScheme(s))
	require.NoError(t, v1alpha1.AddToScheme(s))
	return s
}

func gitRepo(ns, name, artifactURL, digest string, ready bool) *sourcev1.GitRepository {
	status := metav1.ConditionFalse
	if ready {
		status = metav1.ConditionTrue
	}
	r := &sourcev1.GitRepository{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Status: sourcev1.GitRepositoryStatus{
			Conditions: []metav1.Condition{{Type: "Ready", Status: status, Reason: "Test", LastTransitionTime: metav1.Now()}},
		},
	}
	if artifactURL != "" {
		r.Status.Artifact = &meta.Artifact{
			URL:            artifactURL,
			Revision:       "main@sha1:abc",
			Digest:         digest,
			Path:           "gitrepository/x/y/abc.tar.gz",
			LastUpdateTime: metav1.Now(),
		}
	}
	return r
}

const talosDir = "reconciliation/clusters/c1/.generated/talos"

func goodArchive(t *testing.T) []byte {
	return tarGz(t,
		entry{name: "reconciliation/", typeflag: tar.TypeDir},
		reg(talosDir+"/n1/machineconfig.yaml", "a: 1\n"),
		reg(talosDir+"/n1/node.yaml", "name: n1\n"),
		reg("reconciliation/clusters/c2/.generated/talos/n9/node.yaml", "name: n9\n"),
		reg("README.md", "hello\n"),
	)
}

func TestFetch(t *testing.T) {
	good := goodArchive(t)
	tests := []struct {
		name    string
		archive []byte
		digest  string // empty means the archive's own digest
		handler http.HandlerFunc
		ready   bool
		noArt   bool
		missing bool
		ref     v1alpha1.SourceReference
		path    string
		opts    []Option
		wantErr error
		errText string
		want    map[string]string
	}{
		{
			name: "path filtering", archive: good, ready: true, path: talosDir,
			want: map[string]string{"n1/machineconfig.yaml": "a: 1\n", "n1/node.yaml": "name: n1\n"},
		},
		{
			name: "path with leading dot and trailing slash", archive: good, ready: true, path: "./" + talosDir + "/",
			want: map[string]string{"n1/machineconfig.yaml": "a: 1\n", "n1/node.yaml": "name: n1\n"},
		},
		{name: "root path keeps everything", archive: good, ready: true, path: ".", want: map[string]string{
			talosDir + "/n1/machineconfig.yaml":                        "a: 1\n",
			talosDir + "/n1/node.yaml":                                 "name: n1\n",
			"reconciliation/clusters/c2/.generated/talos/n9/node.yaml": "name: n9\n",
			"README.md": "hello\n",
		}},
		{name: "path not in artifact", archive: good, ready: true, path: "nope", wantErr: ErrPathNotFound},
		{name: "requested path escapes", archive: good, ready: true, path: "a/../../etc", wantErr: ErrUnsafeArchive},
		{name: "requested path absolute", archive: good, ready: true, path: "/etc", wantErr: ErrUnsafeArchive},
		{name: "digest mismatch", archive: good, digest: sha([]byte("other")), ready: true, path: talosDir, errText: "digest is"},
		{name: "unsupported digest algorithm", archive: good, digest: "sha512:abcd", ready: true, path: talosDir, errText: "not supported"},
		{name: "malformed digest", archive: good, digest: "sha256:zz", ready: true, path: talosDir, errText: "not a sha256"},
		{
			name: "redirect refused", ready: true, path: talosDir, errText: "redirect",
			handler: func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, "/elsewhere", http.StatusFound)
			},
		},
		{
			name: "server error", ready: true, path: talosDir, errText: "500",
			handler: func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) },
		},
		{name: "oversize by content length", archive: good, ready: true, path: talosDir, opts: []Option{WithMaxArtifactSize(10)}, errText: "limit"},
		{
			name: "oversize without content length", ready: true, path: talosDir, opts: []Option{WithMaxArtifactSize(10)}, errText: "exceeds limit",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Transfer-Encoding", "chunked")
				_, _ = w.Write(bytes.Repeat([]byte("x"), 100))
				w.(http.Flusher).Flush()
			},
		},
		{name: "extracted size limit", archive: good, ready: true, path: talosDir, opts: []Option{WithMaxExtractedSize(8)}, errText: "extracts to more than"},
		{name: "file count limit", archive: good, ready: true, path: talosDir, opts: []Option{WithMaxFiles(2)}, errText: "more than 2 entries"},
		{name: "traversal entry", archive: tarGz(t, reg(talosDir+"/n1/node.yaml", "x"), reg("../evil", "x")), ready: true, path: talosDir, wantErr: ErrUnsafeArchive},
		{name: "traversal inside name", archive: tarGz(t, reg("a/b/../../../evil", "x")), ready: true, path: ".", wantErr: ErrUnsafeArchive},
		{name: "absolute entry", archive: tarGz(t, reg("/etc/passwd", "x")), ready: true, path: ".", wantErr: ErrUnsafeArchive},
		{
			name: "symlink outside path fails the artifact", ready: true, path: talosDir, wantErr: ErrUnsafeArchive,
			archive: tarGz(t, reg(talosDir+"/n1/node.yaml", "x"), entry{name: "other/link", typeflag: tar.TypeSymlink, link: "/etc"}),
		},
		{
			name: "hardlink", ready: true, path: ".", wantErr: ErrUnsafeArchive,
			archive: tarGz(t, reg("a", "x"), entry{name: "b", typeflag: tar.TypeLink, link: "a"}),
		},
		{name: "device file", archive: tarGz(t, entry{name: "dev", typeflag: tar.TypeChar}), ready: true, path: ".", wantErr: ErrUnsafeArchive},
		{name: "duplicate entry", archive: tarGz(t, reg("a", "x"), reg("./a", "y")), ready: true, path: ".", wantErr: ErrUnsafeArchive},
		{name: "not gzip", archive: []byte("plain"), ready: true, path: ".", errText: "gzip"},
		{name: "source not ready", archive: good, ready: false, path: talosDir, wantErr: ErrNotReady},
		{name: "source without artifact", ready: true, noArt: true, path: talosDir, wantErr: ErrNotReady},
		{name: "source missing", missing: true, path: talosDir, wantErr: ErrNotReady},
		{
			name: "other namespace refused by default", archive: good, ready: true, path: talosDir,
			ref: v1alpha1.SourceReference{Name: "repo", Namespace: "flux-system"}, wantErr: ErrNamespaceNotAllowed,
		},
		{
			name: "allowed list replaces own namespace", archive: good, ready: true, path: talosDir,
			opts: []Option{WithAllowedNamespaces("flux-system")}, wantErr: ErrNamespaceNotAllowed,
		},
		{
			name: "allowed namespace", archive: good, ready: true, path: talosDir + "/n1",
			ref:  v1alpha1.SourceReference{Name: "repo", Namespace: "flux-system"},
			opts: []Option{WithAllowedNamespaces("flux-system")},
			want: map[string]string{"machineconfig.yaml": "a: 1\n", "node.yaml": "name: n1\n"},
		},
		{
			name: "unsupported kind", archive: good, ready: true, path: talosDir,
			ref: v1alpha1.SourceReference{Kind: "OCIRepository", Name: "repo"}, errText: "not supported",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := tt.handler
			if h == nil {
				h = func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(tt.archive) }
			}
			srv := httptest.NewServer(h)
			defer srv.Close()

			ref := tt.ref
			if ref.Name == "" {
				ref = v1alpha1.SourceReference{Kind: "GitRepository", Name: "repo"}
			}
			ns := ref.Namespace
			if ns == "" {
				ns = "talos-system"
			}
			digest := tt.digest
			if digest == "" {
				digest = sha(tt.archive)
			}
			artURL := srv.URL + "/gitrepository/x/y/abc.tar.gz"
			if tt.noArt {
				artURL = ""
			}
			b := fake.NewClientBuilder().WithScheme(testScheme(t))
			if !tt.missing {
				b = b.WithObjects(gitRepo(ns, "repo", artURL, digest, tt.ready))
			}

			f := NewFetcher(b.Build(), tt.opts...)
			got, err := f.Fetch(context.Background(), ref, "talos-system", tt.path)
			switch {
			case tt.wantErr != nil:
				require.ErrorIs(t, err, tt.wantErr)
				return
			case tt.errText != "":
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.errText)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, got.Revision, "main@sha1:abc")
			assert.Equal(t, got.Digest, digest)
			files := map[string]string{}
			err = fs.WalkDir(got.FS, ".", func(p string, d fs.DirEntry, err error) error {
				if err != nil || d.IsDir() {
					return err
				}
				b, err := fs.ReadFile(got.FS, p)
				files[p] = string(b)
				return err
			})
			require.NoError(t, err)
			assert.Equal(t, files, tt.want)
		})
	}
}

func TestFetchHostOverride(t *testing.T) {
	archive := goodArchive(t)
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_, _ = w.Write(archive)
	}))
	defer srv.Close()
	u, err := url.Parse(srv.URL)
	require.NoError(t, err)

	repo := gitRepo("talos-system", "repo",
		"http://source-controller.flux-system.svc.cluster.local./gitrepository/x/y/abc.tar.gz", sha(archive), true)
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(repo).Build()
	f := NewFetcher(c, WithHostOverride(u.Host), WithHTTPClient(srv.Client()))
	got, err := f.Fetch(context.Background(), v1alpha1.SourceReference{Name: "repo"}, "talos-system", talosDir)
	require.NoError(t, err)
	assert.Equal(t, gotPath, "/gitrepository/x/y/abc.tar.gz")
	_, err = fs.Stat(got.FS, "n1/node.yaml")
	assert.NoError(t, err)
}

func TestFetchContextCancelled(t *testing.T) {
	archive := goodArchive(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(archive) }))
	defer srv.Close()
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).
		WithObjects(gitRepo("talos-system", "repo", srv.URL+"/a.tar.gz", sha(archive), true)).Build()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := NewFetcher(client.Reader(c)).Fetch(ctx, v1alpha1.SourceReference{Name: "repo"}, "talos-system", talosDir)
	require.Error(t, err)
	assert.True(t, strings.Contains(err.Error(), "context canceled"))
}
