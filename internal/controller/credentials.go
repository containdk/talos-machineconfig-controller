package controller

import (
	"context"
	"errors"
	"fmt"
	"sync"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
	"github.com/containdk/talos-machineconfig-controller/internal/kubernetes"
	"github.com/containdk/talos-machineconfig-controller/internal/talos"
	"github.com/containdk/talos-machineconfig-controller/pkg/machineconfig"
)

// Default keys of the Secrets a TalosCluster references.
const (
	defaultTalosconfigKey = "talosconfig"
	defaultKubeconfigKey  = "kubeconfig"
)

// Condition reasons shared by both reconcilers.
const (
	reasonSecretNotFound = "SecretNotFound"
	reasonSecretInvalid  = "SecretInvalid"
)

// credentialError is a problem with a TalosCluster's Secrets. Reason goes into a
// condition; the message names Secrets and keys, never their content.
type credentialError struct {
	Reason  string
	Message string
}

func (e *credentialError) Error() string { return e.Message }

// credentials are the contents of a TalosCluster's Secrets, held in memory only.
type credentials struct {
	Talosconfig []byte
	// Kubeconfig is nil for the cluster the controller runs in.
	Kubeconfig []byte
	Secrets    machineconfig.Secrets

	// Version identifies the cluster object and the Secret versions, so cached
	// clients are rebuilt when any of them changes.
	TalosVersion string
	KubeVersion  string
}

// loadCredentials reads the Secrets a TalosCluster references. When withSecrets
// is false the cluster Secret is not read.
func loadCredentials(ctx context.Context, c client.Reader, tc *v1alpha1.TalosCluster, withSecrets bool) (*credentials, error) {
	out := &credentials{}

	key := tc.Spec.TalosconfigSecretRef.Key
	if key == "" {
		key = defaultTalosconfigKey
	}
	data, rv, err := secretKey(ctx, c, tc.Namespace, tc.Spec.TalosconfigSecretRef.Name, key)
	if err != nil {
		return nil, err
	}
	out.Talosconfig = data
	out.TalosVersion = fmt.Sprintf("%s/%s/%s", tc.UID, rv, tc.Spec.Context)

	if ref := tc.Spec.KubeconfigSecretRef; ref != nil {
		key := ref.Key
		if key == "" {
			key = defaultKubeconfigKey
		}
		data, rv, err := secretKey(ctx, c, tc.Namespace, ref.Name, key)
		if err != nil {
			return nil, err
		}
		out.Kubeconfig = data
		out.KubeVersion = fmt.Sprintf("%s/%s", tc.UID, rv)
	} else {
		out.KubeVersion = fmt.Sprintf("%s/in-cluster", tc.UID)
	}

	if !withSecrets {
		return out, nil
	}
	name := tc.Spec.SecretsSecretRef.Name
	// Without talos-secrets.yaml the set reconciler recovers the bundle from a
	// running control plane; see clusterSecrets.
	ts, err := optionalSecretKey(ctx, c, tc.Namespace, name, machineconfig.SecretKeyTalosSecrets)
	if err != nil {
		return nil, err
	}
	// Only ${bootstrap-secret:...} tokens need bootstrap-secrets.yaml, and
	// Resolve reports such a token as unresolved when the key is absent.
	bs, err := optionalSecretKey(ctx, c, tc.Namespace, name, machineconfig.SecretKeyBootstrapSecrets)
	if err != nil {
		return nil, err
	}
	out.Secrets = machineconfig.Secrets{TalosSecrets: ts, BootstrapSecrets: bs}
	return out, nil
}

// optionalSecretKey reads key like secretKey, but returns no data and no error
// when the Secret exists without the key or with it empty.
func optionalSecretKey(ctx context.Context, c client.Reader, namespace, name, key string) ([]byte, error) {
	data, _, err := secretKey(ctx, c, namespace, name, key)
	var ce *credentialError
	// secretKey reports a missing or empty key, and nothing else, as SecretInvalid.
	if errors.As(err, &ce) && ce.Reason == reasonSecretInvalid {
		return nil, nil
	}
	return data, err
}

func secretKey(ctx context.Context, c client.Reader, namespace, name, key string) ([]byte, string, error) {
	var s corev1.Secret
	if err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, &s); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, "", &credentialError{Reason: reasonSecretNotFound, Message: fmt.Sprintf("Secret %s/%s not found", namespace, name)}
		}
		return nil, "", fmt.Errorf("reading Secret %s/%s: %w", namespace, name, err)
	}
	data, ok := s.Data[key]
	if !ok || len(data) == 0 {
		return nil, "", &credentialError{Reason: reasonSecretInvalid, Message: fmt.Sprintf("Secret %s/%s has no key %q", namespace, name, key)}
	}
	return data, s.ResourceVersion, nil
}

// clientCache keeps one Talos client and one Kubernetes cluster per TalosCluster.
// Talos clients hold gRPC connections, so a replaced one is closed.
type clientCache struct {
	mu      sync.Mutex
	talos   map[types.NamespacedName]talosEntry
	kube    map[types.NamespacedName]kubeEntry
	readers map[types.NamespacedName]readerEntry
	// bundles holds talos-secrets.yaml recovered from a control plane, keyed
	// like the Talos client, so a new credential recovers it again.
	bundles map[types.NamespacedName]bundleEntry
}

type bundleEntry struct {
	version string
	data    []byte
}

// bundle returns the recovered bundle cached for the credential version.
func (c *clientCache) bundle(key types.NamespacedName, version string) []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.bundles[key]; ok && e.version == version {
		return e.data
	}
	return nil
}

func (c *clientCache) setBundle(key types.NamespacedName, version string, data []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.bundles == nil {
		c.bundles = map[types.NamespacedName]bundleEntry{}
	}
	c.bundles[key] = bundleEntry{version: version, data: data}
}

type readerEntry struct {
	version string
	reader  client.Reader
}

type talosEntry struct {
	version string
	client  talos.Client
}

type kubeEntry struct {
	version string
	cluster kubernetes.Cluster
}

func (c *clientCache) talosClient(ctx context.Context, f talos.Factory, key types.NamespacedName, cr *credentials, contextName string) (talos.Client, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.talos == nil {
		c.talos = map[types.NamespacedName]talosEntry{}
	}
	if e, ok := c.talos[key]; ok {
		if e.version == cr.TalosVersion {
			return e.client, nil
		}
		_ = e.client.Close()
		delete(c.talos, key)
	}
	tc, err := f.New(ctx, cr.Talosconfig, contextName)
	if err != nil {
		return nil, err
	}
	c.talos[key] = talosEntry{version: cr.TalosVersion, client: tc}
	return tc, nil
}

func (c *clientCache) kubeCluster(ctx context.Context, f kubernetes.Factory, key types.NamespacedName, cr *credentials) (kubernetes.Cluster, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.kube == nil {
		c.kube = map[types.NamespacedName]kubeEntry{}
	}
	if e, ok := c.kube[key]; ok && e.version == cr.KubeVersion {
		return e.cluster, nil
	}
	kc, err := f.New(ctx, cr.Kubeconfig)
	if err != nil {
		return nil, err
	}
	c.kube[key] = kubeEntry{version: cr.KubeVersion, cluster: kc}
	return kc, nil
}

// reader returns the cached reader of the cluster's own kinds, for the upgrade
// holds. It is keyed like the Kubernetes cluster, on the kubeconfig version.
func (c *clientCache) reader(ctx context.Context, f ReaderFactory, key types.NamespacedName, cr *credentials) (client.Reader, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.readers == nil {
		c.readers = map[types.NamespacedName]readerEntry{}
	}
	if e, ok := c.readers[key]; ok && e.version == cr.KubeVersion {
		return e.reader, nil
	}
	rd, err := f.New(ctx, cr.Kubeconfig)
	if err != nil {
		return nil, err
	}
	c.readers[key] = readerEntry{version: cr.KubeVersion, reader: rd}
	return rd, nil
}

// forget drops and closes the clients of a deleted TalosCluster.
func (c *clientCache) forget(key types.NamespacedName) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.talos[key]; ok {
		_ = e.client.Close()
		delete(c.talos, key)
	}
	delete(c.kube, key)
	delete(c.readers, key)
	delete(c.bundles, key)
}
