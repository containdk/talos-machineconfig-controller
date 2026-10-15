package source

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/yaml"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
	"github.com/containdk/talos-machineconfig-controller/pkg/machineconfig"
)

const (
	// LabelMachineConfigSet marks a snapshot ConfigMap with its MachineConfigSet.
	// A set name longer than a label value allows is shortened, see snapshotLabelValue.
	LabelMachineConfigSet = "talos.netic.dk/machineconfigset"

	// SnapshotKey is the binaryData key holding the snapshot archive.
	SnapshotKey = "snapshot.tar.gz"

	snapshotMetadataFile = "snapshot.yaml"
	snapshotInfix        = "-snapshot-"
	digestPrefixLen      = 12

	// A ConfigMap is limited to 1 MiB including its metadata.
	maxSnapshotSize      = 900 << 10
	maxSnapshotExtracted = 64 << 20
	maxSnapshotFiles     = 2*64 + 1
)

// ErrSnapshotTooLarge means the compressed snapshot does not fit in a ConfigMap.
var ErrSnapshotTooLarge = errors.New("snapshot too large for a ConfigMap")

// ErrSnapshotConflict means a snapshot with the same name holds other content.
var ErrSnapshotConflict = errors.New("snapshot exists with different content")

type snapshotMetadata struct {
	Revision string `json:"revision"`
}

type snapshotStore struct {
	client client.Client
	scheme *runtime.Scheme
}

// NewSnapshotStore returns a SnapshotStore that keeps snapshots in immutable
// ConfigMaps owned by their MachineConfigSet.
func NewSnapshotStore(c client.Client, scheme *runtime.Scheme) SnapshotStore {
	return &snapshotStore{client: c, scheme: scheme}
}

// SnapshotName returns the ConfigMap name for a set and a rollout digest.
func SnapshotName(setName, digest string) (string, error) {
	_, h, ok := strings.Cut(digest, ":")
	if !ok || len(h) < digestPrefixLen {
		return "", fmt.Errorf("digest %q is not <algorithm>:<hex>", digest)
	}
	if _, err := hex.DecodeString(h); err != nil {
		return "", fmt.Errorf("digest %q is not <algorithm>:<hex>", digest)
	}
	suffix := snapshotInfix + strings.ToLower(h[:digestPrefixLen])
	base := setName
	if maxBase := validation.DNS1123SubdomainMaxLength - len(suffix); len(base) > maxBase {
		base = strings.TrimRight(base[:maxBase], "-.")
	}
	return base + suffix, nil
}

// snapshotLabelValue returns the set name, or for a name longer than 63
// characters a prefix plus a hash of the full name, so the label stays valid
// and still distinguishes sets.
func snapshotLabelValue(setName string) string {
	if len(setName) <= validation.LabelValueMaxLength {
		return setName
	}
	sum := sha256.Sum256([]byte(setName))
	h := hex.EncodeToString(sum[:])[:digestPrefixLen]
	prefix := strings.TrimRight(setName[:validation.LabelValueMaxLength-len(h)-1], "-.")
	return prefix + "-" + h
}

func (s *snapshotStore) Save(ctx context.Context, owner *v1alpha1.MachineConfigSet, digest string, snap Snapshot) (string, error) {
	name, err := SnapshotName(owner.Name, digest)
	if err != nil {
		return "", err
	}
	data, err := encodeSnapshot(snap)
	if err != nil {
		return "", err
	}
	if len(data) > maxSnapshotSize {
		return "", fmt.Errorf("%w: %d bytes compressed, limit is %d", ErrSnapshotTooLarge, len(data), maxSnapshotSize)
	}

	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: owner.Namespace,
			Labels:    map[string]string{LabelMachineConfigSet: snapshotLabelValue(owner.Name)},
		},
		Immutable:  new(true),
		BinaryData: map[string][]byte{SnapshotKey: data},
	}
	if err := controllerutil.SetControllerReference(owner, cm, s.scheme); err != nil {
		return "", fmt.Errorf("set owner of snapshot %s: %w", name, err)
	}
	err = s.client.Create(ctx, cm)
	if err == nil {
		return name, nil
	}
	if !apierrors.IsAlreadyExists(err) {
		return "", fmt.Errorf("create snapshot %s/%s: %w", owner.Namespace, name, err)
	}

	existing, err := s.Load(ctx, owner.Namespace, name)
	if err != nil {
		return "", fmt.Errorf("compare with existing snapshot %s/%s: %w", owner.Namespace, name, err)
	}
	if !sameSnapshot(existing, &snap) {
		return "", fmt.Errorf("%w: %s/%s", ErrSnapshotConflict, owner.Namespace, name)
	}
	return name, nil
}

func (s *snapshotStore) Load(ctx context.Context, namespace, name string) (*Snapshot, error) {
	var cm corev1.ConfigMap
	if err := s.client.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, &cm); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("%w: %s/%s", ErrSnapshotNotFound, namespace, name)
		}
		return nil, fmt.Errorf("get snapshot %s/%s: %w", namespace, name, err)
	}
	data, ok := cm.BinaryData[SnapshotKey]
	if !ok {
		return nil, fmt.Errorf("snapshot %s/%s has no %s", namespace, name, SnapshotKey)
	}
	snap, err := decodeSnapshot(data)
	if err != nil {
		return nil, fmt.Errorf("decode snapshot %s/%s: %w", namespace, name, err)
	}
	return snap, nil
}

func (s *snapshotStore) Delete(ctx context.Context, namespace, name string) error {
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}}
	if err := client.IgnoreNotFound(s.client.Delete(ctx, cm)); err != nil {
		return fmt.Errorf("delete snapshot %s/%s: %w", namespace, name, err)
	}
	return nil
}

// encodeSnapshot writes a deterministic tar.gz. Determinism is a convenience
// only: Save compares decoded content, so a different gzip encoder after an
// upgrade does not turn an identical snapshot into a conflict.
func encodeSnapshot(snap Snapshot) ([]byte, error) {
	nodes := slices.Clone(snap.Nodes)
	slices.SortFunc(nodes, func(a, b machineconfig.NodeConfig) int { return strings.Compare(a.Node.Name, b.Node.Name) })

	meta, err := yaml.Marshal(snapshotMetadata{Revision: snap.Revision})
	if err != nil {
		return nil, err
	}
	type file struct {
		name string
		data []byte
	}
	files := []file{{snapshotMetadataFile, meta}}
	seen := map[string]struct{}{}
	for _, n := range nodes {
		if err := validNodeName(n.Node.Name); err != nil {
			return nil, err
		}
		if _, dup := seen[n.Node.Name]; dup {
			return nil, fmt.Errorf("duplicate node %q in snapshot", n.Node.Name)
		}
		seen[n.Node.Name] = struct{}{}
		nodeYAML, err := yaml.Marshal(n.Node)
		if err != nil {
			return nil, fmt.Errorf("encode node %q: %w", n.Node.Name, err)
		}
		files = append(files,
			file{n.Node.Name + "/" + machineconfig.MachineConfigFile, n.Tokenized},
			file{n.Node.Name + "/" + machineconfig.NodeFile, nodeYAML},
		)
	}

	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, f := range files {
		hdr := &tar.Header{
			Typeflag: tar.TypeReg,
			Name:     f.name,
			Mode:     0o644,
			Size:     int64(len(f.data)),
			ModTime:  time.Unix(0, 0),
			Format:   tar.FormatPAX,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return nil, err
		}
		if _, err := tw.Write(f.data); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func validNodeName(n string) error {
	if n == "" || n == "." || n == ".." || strings.ContainsAny(n, "/\\") {
		return fmt.Errorf("node name %q cannot be a directory name", n)
	}
	return nil
}

func decodeSnapshot(data []byte) (*Snapshot, error) {
	fsys, err := extract(bytes.NewReader(data), ".", extractLimits{maxBytes: maxSnapshotExtracted, maxFiles: maxSnapshotFiles})
	if err != nil {
		return nil, err
	}
	metaData, err := fs.ReadFile(fsys, snapshotMetadataFile)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", snapshotMetadataFile, err)
	}
	var meta snapshotMetadata
	if err := yaml.Unmarshal(metaData, &meta); err != nil {
		return nil, fmt.Errorf("parse %s: %w", snapshotMetadataFile, err)
	}

	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return nil, err
	}
	snap := &Snapshot{Revision: meta.Revision}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		tokenized, err := fs.ReadFile(fsys, name+"/"+machineconfig.MachineConfigFile)
		if err != nil {
			return nil, fmt.Errorf("node %q: %w", name, err)
		}
		nodeYAML, err := fs.ReadFile(fsys, name+"/"+machineconfig.NodeFile)
		if err != nil {
			return nil, fmt.Errorf("node %q: %w", name, err)
		}
		var node machineconfig.Node
		if err := yaml.UnmarshalStrict(nodeYAML, &node); err != nil {
			return nil, fmt.Errorf("node %q: parse %s: %w", name, machineconfig.NodeFile, err)
		}
		if node.Name != name {
			return nil, fmt.Errorf("node %q: %s names %q", name, machineconfig.NodeFile, node.Name)
		}
		snap.Nodes = append(snap.Nodes, machineconfig.NodeConfig{Node: node, Tokenized: tokenized})
	}
	return snap, nil
}

func sameSnapshot(a, b *Snapshot) bool {
	if a.Revision != b.Revision || len(a.Nodes) != len(b.Nodes) {
		return false
	}
	byName := make(map[string]machineconfig.NodeConfig, len(a.Nodes))
	for _, n := range a.Nodes {
		byName[n.Node.Name] = n
	}
	for _, n := range b.Nodes {
		m, ok := byName[n.Node.Name]
		if !ok || m.Node != n.Node || !bytes.Equal(m.Tokenized, n.Tokenized) {
			return false
		}
	}
	return true
}
