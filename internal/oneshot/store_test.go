package oneshot

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
)

func testStore(t *testing.T, path string) *store {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	s, err := openStore(scheme, "edge", path, true)
	require.NoError(t, err)
	return s
}

func configMap(value string) *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "local", Name: "a"}, Data: map[string]string{"k": value}}
}

func TestStoreKeepsObjectsBetweenRuns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	s := testStore(t, path)
	cm := configMap("1")
	require.NoError(t, s.Create(t.Context(), cm))
	require.NoError(t, s.Create(t.Context(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "local", Name: "s"}, Data: map[string][]byte{"k": []byte("v")}}))
	assert.True(t, apierrors.IsAlreadyExists(s.Create(t.Context(), configMap("2"))))

	s = testStore(t, path)
	var got corev1.ConfigMap
	require.NoError(t, s.Get(t.Context(), client.ObjectKeyFromObject(cm), &got))
	assert.Equal(t, "1", got.Data["k"])
	err := s.Get(t.Context(), client.ObjectKey{Namespace: "local", Name: "s"}, &corev1.Secret{})
	assert.True(t, apierrors.IsNotFound(err), "a Secret is never written")

	got.Data["k"] = "2"
	require.NoError(t, s.Update(t.Context(), &got))
	assert.NotEqual(t, cm.ResourceVersion, got.ResourceVersion, "versions go on after a restart")
	assert.True(t, apierrors.IsConflict(s.Update(t.Context(), cm)), "a stale object is refused")
	assert.True(t, apierrors.IsConflict(s.Delete(t.Context(), &got, client.Preconditions{ResourceVersion: &cm.ResourceVersion})))
	require.NoError(t, s.Delete(t.Context(), &got))
	assert.True(t, apierrors.IsNotFound(s.Delete(t.Context(), &got)))
}

// Status is persisted before an action runs, so a write that fails must fail
// the patch and leave the old object in place.
func TestStoreWriteFailure(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	require.NoError(t, os.Mkdir(dir, 0o700))
	s := testStore(t, filepath.Join(dir, "state.json"))
	set := &v1alpha1.MachineConfigSet{ObjectMeta: metav1.ObjectMeta{Namespace: "local", Name: "edge"}}
	require.NoError(t, s.Create(t.Context(), set))
	require.NoError(t, os.RemoveAll(dir))

	set.Status.LastAppliedRevision = "new"
	require.Error(t, s.Status().Patch(t.Context(), set, client.Merge))
	var got v1alpha1.MachineConfigSet
	require.NoError(t, s.Get(t.Context(), client.ObjectKeyFromObject(set), &got))
	assert.Empty(t, got.Status.LastAppliedRevision)
}

func TestOpenStoreRefusesAForeignFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	for name, content := range map[string]string{
		"another cluster": `{"version":1,"cluster":"other","objects":{}}`,
		"another version": `{"version":2,"cluster":"edge","objects":{}}`,
		"not JSON":        `x`,
	} {
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
		_, err := openStore(runtime.NewScheme(), "edge", path, true)
		require.Error(t, err, name)
	}
}

func TestLockState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	unlock, err := lockState(path)
	require.NoError(t, err)
	_, err = lockState(path)
	require.ErrorContains(t, err, "another run holds")
	unlock()
	unlock, err = lockState(path)
	require.NoError(t, err)
	unlock()
}

func TestReadDirectory(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600))
	}
	write("n1/node.yaml", "a")
	first, err := readDirectory(dir)
	require.NoError(t, err)

	write(".git/HEAD", "x")
	same, err := readDirectory(dir)
	require.NoError(t, err)
	assert.Equal(t, first.revision, same.revision, "hidden files are left out")

	write("n1/node.yaml", "b")
	changed, err := readDirectory(dir)
	require.NoError(t, err)
	assert.NotEqual(t, first.revision, changed.revision)

	require.NoError(t, os.Symlink("node.yaml", filepath.Join(dir, "n1", "link.yaml")))
	_, err = readDirectory(dir)
	require.ErrorContains(t, err, "not a regular file")
}
