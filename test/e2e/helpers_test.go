//go:build e2e

package e2e

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	meta "github.com/fluxcd/pkg/apis/meta"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	"github.com/siderolabs/talos/pkg/machinery/config/configpatcher"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
	"github.com/containdk/talos-machineconfig-controller/internal/diff"
	"github.com/containdk/talos-machineconfig-controller/pkg/machineconfig"
)

// command runs name with args and returns its standard output. The error
// carries standard error.
func command(ctx context.Context, env []string, name string, args ...string) (string, error) {
	return commandIn(ctx, "", env, name, args...)
}

// commandIn runs name in dir, or in the current directory when dir is empty.
func commandIn(ctx context.Context, dir string, env []string, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return stdout.String(), fmt.Errorf("%s %s: %w\n%s", name, strings.Join(args, " "), err, stderr.String())
	}
	return stdout.String(), nil
}

func (e *environment) talosctl(ctx context.Context, args ...string) (string, error) {
	return command(ctx, nil, "talosctl", append([]string{"--talosconfig", e.talosconfig}, args...)...)
}

func (e *environment) kubectl(ctx context.Context, args ...string) (string, error) {
	return command(ctx, nil, "kubectl", append([]string{"--kubeconfig", e.kubeconfig}, args...)...)
}

func newKubeClient(kubeconfig string) (client.Client, error) {
	cfg, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	if err != nil {
		return nil, err
	}
	// The outage scenarios drop packets to the API, and a request without a
	// timeout would wait for TCP to give up.
	cfg.Timeout = 30 * time.Second
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, v1alpha1.AddToScheme, sourcev1.AddToScheme} {
		if err := add(scheme); err != nil {
			return nil, err
		}
	}
	return client.New(cfg, client.Options{Scheme: scheme})
}

// nameNodes replaces talosctl's machine names with the Kubernetes Node names,
// matched on the internal IP.
func (e *environment) nameNodes(ctx context.Context, machines []node) ([]node, error) {
	var list corev1.NodeList
	if err := e.kube.List(ctx, &list); err != nil {
		return nil, err
	}
	byIP := map[string]string{}
	for _, n := range list.Items {
		for _, a := range n.Status.Addresses {
			if a.Type == corev1.NodeInternalIP {
				byIP[a.Address] = n.Name
			}
		}
	}
	out := make([]node, 0, len(machines))
	for _, m := range machines {
		name, ok := byIP[m.IP]
		if !ok {
			return nil, fmt.Errorf("no Kubernetes Node has the address %s", m.IP)
		}
		out = append(out, node{Name: name, IP: m.IP, Role: m.Role})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// startHelpers starts the registry the nodes pull the controller from, and
// the web server that stands in for source-controller's artifact storage.
// Both publish a host port, which the nodes and pods reach on the gateway.
func (e *environment) startHelpers(ctx context.Context) error {
	if err := os.MkdirAll(e.artifactDir(), 0o755); err != nil {
		return err
	}
	helpers := []struct {
		name string
		args []string
	}{
		{e.name + "-registry", []string{"-p", fmt.Sprintf("%d:5000", e.registryPort), registryImage}},
		{e.name + "-artifacts", []string{
			"-p", fmt.Sprintf("%d:80", e.artifactPort),
			"-v", e.artifactDir() + ":/usr/share/nginx/html:ro",
			artifactImage,
		}},
	}
	for _, h := range helpers {
		// make test-e2e-clean finds the helpers of a run that died by this label.
		args := append([]string{"run", "-d", "--name", h.name, "--label", "talos-machineconfig-controller.e2e=true"}, h.args...)
		if _, err := command(ctx, nil, "docker", args...); err != nil {
			return err
		}
		e.containers = append(e.containers, h.name)
	}
	return nil
}

func (e *environment) artifactDir() string { return filepath.Join(e.dir, "artifacts") }

func (e *environment) pushImage(ctx context.Context) error {
	local := fmt.Sprintf("localhost:%d/%s:%s", e.registryPort, imageRepository, imageTag)
	if _, err := command(ctx, nil, "docker", "build", "-t", local, e.repoRoot); err != nil {
		return err
	}
	// The registry container needs a moment before it accepts a push.
	return retry(ctx, 30*time.Second, func() error {
		_, err := command(ctx, nil, "docker", "push", local)
		return err
	})
}

// apiBlockImage is the image of the agent that cuts the Kubernetes API on
// the control planes, built from test/e2e/apiblock.
const apiBlockImage = "tmc-e2e-apiblock"

// pushAPIBlockImage builds and pushes the API block agent, which only the
// three-control-plane scenarios run.
func (e *environment) pushAPIBlockImage(ctx context.Context) error {
	if e.controlPlanes == 1 {
		return nil
	}
	local := fmt.Sprintf("localhost:%d/%s:%s", e.registryPort, apiBlockImage, imageTag)
	if _, err := command(ctx, nil, "docker", "build", "-t", local, filepath.Join(e.repoRoot, "test/e2e/apiblock")); err != nil {
		return err
	}
	_, err := command(ctx, nil, "docker", "push", local)
	return err
}

// adopt reads every node's configuration and recovers the secrets bundle from
// the control plane's, which is what an operator does to bring an existing
// cluster under the controller.
func (e *environment) adopt(ctx context.Context) error {
	for _, n := range e.nodes {
		cfg, err := e.machineConfig(ctx, n, "v1alpha1")
		if err != nil {
			return err
		}
		e.adopted[n.Name] = cfg
		// The controller treats a node as in sync only when both slots match,
		// so report any difference between them, by path only. A node that
		// booted from its STATE partition has no persisted resource at all,
		// which decision 21 covers.
		persisted, err := e.machineConfig(ctx, n, "persistent")
		if errors.Is(err, errNotFound) {
			log.Printf("e2e: node %s has no persisted MachineConfig", n.Name)
			continue
		}
		if err != nil {
			return err
		}
		res, err := diff.Compare(cfg, persisted)
		if err != nil {
			return fmt.Errorf("node %s: compare the active and persisted configuration: %w", n.Name, err)
		}
		for _, c := range res.Changes {
			log.Printf("e2e: node %s: persisted configuration differs from the active one at %s (%s)", n.Name, c.Path, c.Class)
		}
	}
	cpFile := filepath.Join(e.dir, "controlplane.yaml")
	if err := os.WriteFile(cpFile, e.adopted[e.controlPlane().Name], 0o600); err != nil {
		return err
	}
	secretsFile := filepath.Join(e.dir, "talos-secrets.yaml")
	if _, err := command(ctx, nil, "talosctl", "gen", "secrets", "--from-controlplane-config", cpFile,
		"--output-file", secretsFile, "--force"); err != nil {
		return err
	}
	var err error
	e.talosSecrets, err = os.ReadFile(secretsFile)
	return err
}

// publish writes the adopted configurations, each with patch applied when it
// is not empty, as a new Flux artifact and points the GitRepository at it. It
// returns the artifact revision.
func (e *environment) publish(ctx context.Context, patch string) (string, error) {
	return e.publishEach(ctx, func(_ node, cfg []byte) ([]byte, error) {
		if patch == "" {
			return cfg, nil
		}
		return applyPatch(cfg, patch)
	})
}

// publishEach is publish with a change of its own for each node: edit gets
// the node's adopted configuration and returns the one to publish.
func (e *environment) publishEach(ctx context.Context, edit func(n node, adopted []byte) ([]byte, error)) (string, error) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, n := range e.nodes {
		resolved, err := edit(n, e.adopted[n.Name])
		if err != nil {
			return "", fmt.Errorf("node %s: %w", n.Name, err)
		}
		tokenized, err := machineconfig.Tokenize(resolved)
		if err != nil {
			return "", fmt.Errorf("node %s: tokenize: %w", n.Name, err)
		}
		nodeYAML, err := yaml.Marshal(machineconfig.Node{Name: n.Name, Role: n.Role, Address: n.IP})
		if err != nil {
			return "", err
		}
		for file, content := range map[string][]byte{machineconfig.MachineConfigFile: tokenized, machineconfig.NodeFile: nodeYAML} {
			hdr := &tar.Header{Name: path.Join(artifactRoot, n.Name, file), Mode: 0o644, Size: int64(len(content)), Typeflag: tar.TypeReg}
			if err := tw.WriteHeader(hdr); err != nil {
				return "", err
			}
			if _, err := tw.Write(content); err != nil {
				return "", err
			}
		}
	}
	if err := tw.Close(); err != nil {
		return "", err
	}
	if err := gz.Close(); err != nil {
		return "", err
	}

	sum := sha256.Sum256(buf.Bytes())
	digest := hex.EncodeToString(sum[:])
	e.revision++
	file := fmt.Sprintf("rev-%d-%s.tar.gz", e.revision, digest[:12])
	if err := os.WriteFile(filepath.Join(e.artifactDir(), file), buf.Bytes(), 0o644); err != nil {
		return "", err
	}

	var repo sourcev1.GitRepository
	if err := e.kube.Get(ctx, types.NamespacedName{Namespace: sourceNamespace, Name: sourceName}, &repo); err != nil {
		return "", err
	}
	size := int64(buf.Len())
	revision := "main@sha1:" + digest[:40]
	now := metav1.Now()
	repo.Status.ObservedGeneration = repo.Generation
	repo.Status.Artifact = &meta.Artifact{
		Path:           "gitrepository/flux-system/talos-machineconfig/" + file,
		URL:            fmt.Sprintf("http://%s:%d/%s", e.gateway, e.artifactPort, file),
		Revision:       revision,
		Digest:         "sha256:" + digest,
		LastUpdateTime: now,
		Size:           &size,
	}
	repo.Status.Conditions = []metav1.Condition{{
		Type:               meta.ReadyCondition,
		Status:             metav1.ConditionTrue,
		Reason:             meta.SucceededReason,
		Message:            "stored artifact for revision " + revision,
		ObservedGeneration: repo.Generation,
		LastTransitionTime: now,
	}}
	if err := e.kube.Status().Update(ctx, &repo); err != nil {
		return "", err
	}
	log.Printf("e2e: published revision %d (%s)", e.revision, revision)
	return revision, nil
}

func applyPatch(cfg []byte, patch string) ([]byte, error) {
	patches, err := configpatcher.LoadPatches([]string{patch})
	if err != nil {
		return nil, err
	}
	out, err := configpatcher.Apply(configpatcher.WithBytes(cfg), patches)
	if err != nil {
		return nil, err
	}
	return out.Bytes()
}

// install deploys the controller with its Secrets, a GitRepository standing in
// for Flux, and a TalosCluster and MachineConfigSet in DiffOnly.
func (e *environment) install(ctx context.Context) error {
	crd := filepath.Join(e.repoRoot, "internal/controller/testdata/crds/source.toolkit.fluxcd.io_gitrepositories.yaml")
	if _, err := e.kubectl(ctx, "apply", "--server-side", "-f", crd); err != nil {
		return err
	}
	if _, err := e.kubectl(ctx, "wait", "--for=condition=Established", "--timeout=60s",
		"crd/gitrepositories.source.toolkit.fluxcd.io"); err != nil {
		return err
	}

	overlay := filepath.Join(e.dir, "deploy")
	if err := os.MkdirAll(overlay, 0o755); err != nil {
		return err
	}
	// kustomize refuses an absolute path as a resource.
	base, err := filepath.Rel(overlay, filepath.Join(e.repoRoot, "test/e2e/deploy"))
	if err != nil {
		return err
	}
	kustomization := fmt.Sprintf(`apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - %s
images:
  - name: ghcr.io/containdk/talos-machineconfig-controller
    newName: %s/%s
    newTag: %s
replicas:
  - name: talos-machineconfig-controller
    count: %d
`, filepath.ToSlash(base), e.registryHost(), imageRepository, imageTag, e.replicas())
	if err := os.WriteFile(filepath.Join(overlay, "kustomization.yaml"), []byte(kustomization), 0o600); err != nil {
		return err
	}
	manifests, err := e.kubectl(ctx, "kustomize", overlay)
	if err != nil {
		return err
	}
	manifestFile := filepath.Join(e.dir, "controller.yaml")
	if err := os.WriteFile(manifestFile, []byte(manifests), 0o600); err != nil {
		return err
	}
	if _, err := e.kubectl(ctx, "apply", "--server-side", "-f", manifestFile); err != nil {
		return err
	}

	talosconfig, err := os.ReadFile(e.talosconfig)
	if err != nil {
		return err
	}
	objects := []client.Object{
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: sourceNamespace}},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: controllerNamespace, Name: "talosconfig-" + objectName},
			Data:       map[string][]byte{"talosconfig": talosconfig},
		},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: controllerNamespace, Name: "talos-secrets-" + objectName},
			Data: map[string][]byte{
				machineconfig.SecretKeyTalosSecrets:     e.talosSecrets,
				machineconfig.SecretKeyBootstrapSecrets: []byte("{}\n"),
			},
		},
		&sourcev1.GitRepository{
			ObjectMeta: metav1.ObjectMeta{Namespace: sourceNamespace, Name: sourceName},
			Spec: sourcev1.GitRepositorySpec{
				URL:      "https://git.invalid/e2e.git",
				Interval: metav1.Duration{Duration: time.Hour},
			},
		},
	}
	for _, o := range objects {
		if err := e.kube.Create(ctx, o); err != nil && !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("create %T %s: %w", o, o.GetName(), err)
		}
	}
	if _, err := e.publish(ctx, ""); err != nil {
		return err
	}

	cluster := &v1alpha1.TalosCluster{
		ObjectMeta: metav1.ObjectMeta{Namespace: controllerNamespace, Name: objectName},
		Spec: v1alpha1.TalosClusterSpec{
			TalosconfigSecretRef: v1alpha1.SecretKeyReference{Name: "talosconfig-" + objectName},
			SecretsSecretRef:     v1alpha1.LocalObjectReference{Name: "talos-secrets-" + objectName},
			DisruptionBudget:     v1alpha1.DisruptionBudget{MaxUnavailable: 1},
		},
	}
	set := &v1alpha1.MachineConfigSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: controllerNamespace, Name: objectName},
		Spec: v1alpha1.MachineConfigSetSpec{
			ClusterRef: v1alpha1.LocalObjectReference{Name: objectName},
			SourceRef:  v1alpha1.SourceReference{Kind: "GitRepository", Name: sourceName, Namespace: sourceNamespace},
			Mode:       v1alpha1.ModeDiffOnly,
			Path:       artifactRoot,
			Interval:   metav1.Duration{Duration: time.Minute},
			Rollout: v1alpha1.RolloutPolicy{
				RebootPolicy:  v1alpha1.RebootPolicyManual,
				Drain:         v1alpha1.DrainPolicy{Timeout: metav1.Duration{Duration: 5 * time.Minute}},
				RebootTimeout: metav1.Duration{Duration: 10 * time.Minute},
				HealthChecks: v1alpha1.HealthCheckPolicy{
					Timeout:             metav1.Duration{Duration: 5 * time.Minute},
					StabilizationPeriod: metav1.Duration{Duration: 10 * time.Second},
				},
			},
		},
	}
	for _, o := range []client.Object{cluster, set} {
		if err := e.kube.Create(ctx, o); err != nil {
			return fmt.Errorf("create %T: %w", o, err)
		}
	}
	_, err = e.kubectl(ctx, "-n", controllerNamespace, "rollout", "status", "deployment/talos-machineconfig-controller", "--timeout=5m")
	return err
}

// replicas is how many controller replicas run. With one control plane
// there is one, since it stays off the workers the tests reboot; with three,
// two as shipped, so the leader can hand over the node it runs on.
func (e *environment) replicas() int {
	if e.controlPlanes == 1 {
		return 1
	}
	return 2
}

var errNotFound = errors.New("not found")

// machineConfig reads a node's MachineConfig resource: id v1alpha1 is the
// active configuration, persistent the one the next boot loads. A metal node
// keeps no config.yaml on a filesystem talosctl can read, so it comes from the API.
func (e *environment) machineConfig(ctx context.Context, n node, id string) ([]byte, error) {
	out, err := e.talosctl(ctx, "-n", n.IP, "get", "machineconfig", id, "-o", "jsonpath={.spec}")
	if err != nil {
		if strings.Contains(err.Error(), "code = NotFound") {
			return nil, fmt.Errorf("node %s: %s MachineConfig: %w", n.Name, id, errNotFound)
		}
		return nil, err
	}
	if strings.TrimSpace(out) == "" {
		return nil, fmt.Errorf("node %s returned an empty %s MachineConfig", n.Name, id)
	}
	return []byte(out), nil
}

// configVersions returns the resource versions of a node's active and
// persisted MachineConfig. Any Talos write bumps them.
func (e *environment) configVersions(ctx context.Context, n node) (string, error) {
	out, err := e.talosctl(ctx, "-n", n.IP, "get", "machineconfig", "-o", "jsonpath={.metadata.id}={.metadata.version} ")
	if err != nil {
		return "", err
	}
	fields := strings.Fields(out)
	sort.Strings(fields)
	return strings.Join(fields, " "), nil
}

// dumpDiagnostics saves the controller's logs and its objects to diagnostics/
// in the work directory. It holds no secret, so CI can upload it.
func (e *environment) dumpDiagnostics() {
	if e.kube == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	dir := filepath.Join(e.dir, "diagnostics")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		log.Printf("e2e: %v", err)
		return
	}
	dumps := map[string][]string{
		"controller.log":      {"-n", controllerNamespace, "logs", "deployment/talos-machineconfig-controller", "--tail=-1"},
		"objects.yaml":        {"-n", controllerNamespace, "get", "machineconfigsets,talosclusters,configmaps,leases", "-o", "yaml"},
		"gitrepository.yaml":  {"-n", sourceNamespace, "get", "gitrepositories", "-o", "yaml"},
		"events.txt":          {"get", "events", "-A", "--sort-by=.lastTimestamp"},
		"nodes.txt":           {"get", "nodes", "-o", "wide", "--show-labels"},
		"controller-pods.txt": {"-n", controllerNamespace, "get", "pods", "-o", "wide"},
		"apiblock.log":        {"-n", apiBlockNamespace, "logs", "-l", "app=e2e-apiblock", "--prefix", "--tail=-1"},
	}
	for file, args := range dumps {
		out, err := e.kubectl(ctx, args...)
		if err != nil {
			out += "\n" + err.Error()
		}
		if werr := os.WriteFile(filepath.Join(dir, file), []byte(out), 0o644); werr != nil {
			log.Printf("e2e: writing %s: %v", file, werr)
		}
	}
	log.Printf("e2e: diagnostics written to %s", dir)
}

func retry(ctx context.Context, timeout time.Duration, fn func() error) error {
	deadline := time.Now().Add(timeout)
	for {
		err := fn()
		if err == nil || time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}
