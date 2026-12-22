package oneshot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
)

// errUnsupported marks a client call the reconciler does not make today. A
// new one fails loudly here rather than being lost.
var errUnsupported = errors.New("not supported by the local state store")

// persistedKinds are the only kinds written to the state file. Every other
// object, the Secrets above all, stays in memory.
var persistedKinds = map[string]bool{"MachineConfigSet": true, "ConfigMap": true, "Lease": true}

// stateVersion is the format of the state file.
const stateVersion = 1

type stateFile struct {
	Version int                        `json:"version"`
	Cluster string                     `json:"cluster"`
	Objects map[string]json.RawMessage `json:"objects"`
}

// store is the client.Client the reconciler keeps its objects in: a map that
// is written to a file on every change of a persisted kind. It implements the
// calls the reconciler makes and refuses the rest.
type store struct {
	scheme  *runtime.Scheme
	cluster string
	// path is empty for a store that is never written, as for a plan.
	path string

	mu      sync.Mutex
	objects map[string]json.RawMessage
	version int64
}

var _ client.Client = (*store)(nil)

// openStore reads the state file at path, which may not exist yet. With save
// false the store never writes to it.
func openStore(scheme *runtime.Scheme, cluster, path string, save bool) (*store, error) {
	s := &store{scheme: scheme, cluster: cluster, objects: map[string]json.RawMessage{}}
	if save {
		s.path = path
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading the state file: %w", err)
	}
	var f stateFile
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("the state file %s does not parse: %w", path, err)
	}
	if f.Version != stateVersion {
		return nil, fmt.Errorf("the state file %s has version %d, want %d", path, f.Version, stateVersion)
	}
	if f.Cluster != cluster {
		return nil, fmt.Errorf("the state file %s belongs to cluster %q, not %q", path, f.Cluster, cluster)
	}
	for k, raw := range f.Objects {
		s.objects[k] = raw
		var o struct {
			Metadata struct {
				ResourceVersion string `json:"resourceVersion"`
			} `json:"metadata"`
		}
		if err := json.Unmarshal(raw, &o); err != nil {
			return nil, fmt.Errorf("the state file %s does not parse: %w", path, err)
		}
		if v, err := strconv.ParseInt(o.Metadata.ResourceVersion, 10, 64); err == nil {
			s.version = max(s.version, v)
		}
	}
	return s, nil
}

// lockState takes an exclusive lock for the state file, so two runs never act
// on the same cluster from it. The lock ends with the process.
func lockState(path string) (func(), error) {
	f, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("opening the state lock: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("another run holds the state file %s", path)
		}
		return nil, fmt.Errorf("locking the state file: %w", err)
	}
	return func() { _ = f.Close() }, nil
}

func (s *store) key(obj client.Object) (string, string, error) {
	gvk, err := apiutil.GVKForObject(obj, s.scheme)
	if err != nil {
		return "", "", err
	}
	return gvk.Kind, gvk.Kind + "/" + obj.GetNamespace() + "/" + obj.GetName(), nil
}

func notFound(kind, name string) error {
	return apierrors.NewNotFound(schema.GroupResource{Resource: strings.ToLower(kind)}, name)
}

func conflict(kind, name string) error {
	return apierrors.NewConflict(schema.GroupResource{Resource: strings.ToLower(kind)}, name, errors.New("the object has been modified"))
}

// put stores obj under a new resource version and reads it back, so the
// caller sees what a later Get returns, such as times cut to seconds. A
// failed write leaves the store as it was. The caller holds mu.
func (s *store) put(kind, key string, obj client.Object) error {
	previous, existed := s.objects[key]
	s.version++
	obj.SetResourceVersion(strconv.FormatInt(s.version, 10))
	raw, err := json.Marshal(obj)
	if err != nil {
		return err
	}
	s.objects[key] = raw
	if persistedKinds[kind] {
		if err := s.save(); err != nil {
			delete(s.objects, key)
			if existed {
				s.objects[key] = previous
			}
			return err
		}
	}
	return decode(raw, obj)
}

// decode replaces all of obj, where a plain Unmarshal would keep fields that
// raw leaves out.
func decode(raw []byte, obj client.Object) error {
	switch o := obj.(type) {
	case *v1alpha1.MachineConfigSet:
		*o = v1alpha1.MachineConfigSet{}
	case *v1alpha1.TalosCluster:
		*o = v1alpha1.TalosCluster{}
	}
	return json.Unmarshal(raw, obj)
}

// save writes the persisted objects through a temporary file, so a crash
// leaves either the old state or the new one. The caller holds mu.
func (s *store) save() error {
	if s.path == "" {
		return nil
	}
	f := stateFile{Version: stateVersion, Cluster: s.cluster, Objects: map[string]json.RawMessage{}}
	for k, raw := range s.objects {
		if kind, _, _ := strings.Cut(k, "/"); persistedKinds[kind] {
			f.Objects[k] = raw
		}
	}
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	if err := writeFile(s.path, append(b, '\n')); err != nil {
		return fmt.Errorf("writing the state file: %w", err)
	}
	return nil
}

func writeFile(path string, b []byte) error {
	// CreateTemp makes the file readable by its owner only.
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	_, err = tmp.Write(b)
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func (s *store) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	gvk, err := apiutil.GVKForObject(obj, s.scheme)
	if err != nil {
		return err
	}
	raw, ok := s.objects[gvk.Kind+"/"+key.Namespace+"/"+key.Name]
	if !ok {
		return notFound(gvk.Kind, key.Name)
	}
	return decode(raw, obj)
}

// List lists MachineConfigSets, the only kind the reconciler lists.
func (s *store) List(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
	sets, ok := list.(*v1alpha1.MachineConfigSetList)
	if !ok {
		return fmt.Errorf("list %T: %w", list, errUnsupported)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sets.Items = nil
	for k, raw := range s.objects {
		if !strings.HasPrefix(k, "MachineConfigSet/") {
			continue
		}
		var set v1alpha1.MachineConfigSet
		if err := json.Unmarshal(raw, &set); err != nil {
			return err
		}
		sets.Items = append(sets.Items, set)
	}
	return nil
}

func (s *store) Create(_ context.Context, obj client.Object, _ ...client.CreateOption) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	kind, key, err := s.key(obj)
	if err != nil {
		return err
	}
	if _, ok := s.objects[key]; ok {
		return apierrors.NewAlreadyExists(schema.GroupResource{Resource: strings.ToLower(kind)}, obj.GetName())
	}
	return s.put(kind, key, obj)
}

func (s *store) Update(_ context.Context, obj client.Object, _ ...client.UpdateOption) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.replace(obj)
}

// replace stores obj if it is based on the stored version. The caller holds mu.
func (s *store) replace(obj client.Object) error {
	kind, key, err := s.key(obj)
	if err != nil {
		return err
	}
	rv, err := s.resourceVersion(kind, key, obj.GetName())
	if err != nil {
		return err
	}
	if rv != obj.GetResourceVersion() {
		return conflict(kind, obj.GetName())
	}
	return s.put(kind, key, obj)
}

func (s *store) resourceVersion(kind, key, name string) (string, error) {
	raw, ok := s.objects[key]
	if !ok {
		return "", notFound(kind, name)
	}
	var o struct {
		Metadata struct {
			ResourceVersion string `json:"resourceVersion"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(raw, &o); err != nil {
		return "", err
	}
	return o.Metadata.ResourceVersion, nil
}

func (s *store) Delete(_ context.Context, obj client.Object, opts ...client.DeleteOption) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	kind, key, err := s.key(obj)
	if err != nil {
		return err
	}
	rv, err := s.resourceVersion(kind, key, obj.GetName())
	if err != nil {
		return err
	}
	var o client.DeleteOptions
	o.ApplyOptions(opts)
	if p := o.Preconditions; p != nil && p.ResourceVersion != nil && *p.ResourceVersion != rv {
		return conflict(kind, obj.GetName())
	}
	previous := s.objects[key]
	delete(s.objects, key)
	if persistedKinds[kind] {
		if err := s.save(); err != nil {
			s.objects[key] = previous
			return err
		}
	}
	return nil
}

func (s *store) Status() client.SubResourceWriter { return statusWriter{s} }

// statusWriter patches status. The reconciler is the only writer and passes
// the whole object with an optimistic lock, so a patch is a replace.
type statusWriter struct{ s *store }

func (w statusWriter) Patch(_ context.Context, obj client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
	w.s.mu.Lock()
	defer w.s.mu.Unlock()
	return w.s.replace(obj)
}

func (w statusWriter) Create(context.Context, client.Object, client.Object, ...client.SubResourceCreateOption) error {
	return errUnsupported
}

func (w statusWriter) Update(context.Context, client.Object, ...client.SubResourceUpdateOption) error {
	return errUnsupported
}

func (w statusWriter) Apply(context.Context, runtime.ApplyConfiguration, ...client.SubResourceApplyOption) error {
	return errUnsupported
}

func (s *store) Patch(context.Context, client.Object, client.Patch, ...client.PatchOption) error {
	return errUnsupported
}

func (s *store) Apply(context.Context, runtime.ApplyConfiguration, ...client.ApplyOption) error {
	return errUnsupported
}

func (s *store) DeleteAllOf(context.Context, client.Object, ...client.DeleteAllOfOption) error {
	return errUnsupported
}

// SubResource is part of client.Client; the reconciler uses Status only.
func (s *store) SubResource(string) client.SubResourceClient { return nil }

func (s *store) Scheme() *runtime.Scheme { return s.scheme }

// RESTMapper is part of client.Client; nothing maps kinds without an API server.
func (s *store) RESTMapper() meta.RESTMapper { return nil }

func (s *store) GroupVersionKindFor(obj runtime.Object) (schema.GroupVersionKind, error) {
	return apiutil.GVKForObject(obj, s.scheme)
}

func (s *store) IsObjectNamespaced(runtime.Object) (bool, error) { return true, nil }
