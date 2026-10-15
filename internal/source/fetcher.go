package source

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
)

const (
	kindGitRepository = "GitRepository"
	conditionReady    = "Ready"

	defaultMaxArtifactSize  = 64 << 20
	defaultMaxExtractedSize = 256 << 20
	defaultMaxFiles         = 10000
	defaultHTTPTimeout      = 2 * time.Minute
)

var errRedirect = errors.New("artifact server answered with a redirect")

// Option configures a Fetcher.
type Option func(*fetcher)

// WithAllowedNamespaces sets the namespaces a source may live in. The list
// replaces the default, which is the MachineConfigSet's own namespace only.
func WithAllowedNamespaces(namespaces ...string) Option {
	return func(f *fetcher) { f.allowed = slices.Clone(namespaces) }
}

// WithMaxArtifactSize limits the compressed artifact in bytes.
func WithMaxArtifactSize(n int64) Option {
	return func(f *fetcher) { f.maxArtifact = n }
}

// WithMaxExtractedSize limits the total size of all regular files in the archive.
func WithMaxExtractedSize(n int64) Option {
	return func(f *fetcher) { f.limits.maxBytes = n }
}

// WithMaxFiles limits the number of entries in the archive.
func WithMaxFiles(n int) Option {
	return func(f *fetcher) { f.limits.maxFiles = n }
}

// WithHTTPClient sets the client for artifact downloads. Its redirect policy
// is replaced: the controller follows no redirects.
func WithHTTPClient(c *http.Client) Option {
	return func(f *fetcher) { f.http = c }
}

// WithHostOverride replaces the host of every artifact URL, like
// SOURCE_CONTROLLER_LOCALHOST does for Flux's own controllers. Use it when the
// controller runs outside the cluster with source-controller port-forwarded.
func WithHostOverride(host string) Option {
	return func(f *fetcher) { f.hostOverride = host }
}

type fetcher struct {
	client       client.Reader
	http         *http.Client
	allowed      []string
	maxArtifact  int64
	limits       extractLimits
	hostOverride string
}

// NewFetcher returns a Fetcher that reads GitRepository objects through c.
func NewFetcher(c client.Reader, opts ...Option) Fetcher {
	f := &fetcher{
		client:      c,
		http:        &http.Client{Timeout: defaultHTTPTimeout},
		maxArtifact: defaultMaxArtifactSize,
		limits:      extractLimits{maxBytes: defaultMaxExtractedSize, maxFiles: defaultMaxFiles},
	}
	for _, o := range opts {
		o(f)
	}
	hc := *f.http
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return errRedirect }
	f.http = &hc
	return f
}

func (f *fetcher) Fetch(ctx context.Context, ref v1alpha1.SourceReference, defaultNamespace, p string) (*Artifact, error) {
	if ref.Kind != "" && ref.Kind != kindGitRepository {
		return nil, fmt.Errorf("source kind %q is not supported", ref.Kind)
	}
	prefix, err := cleanPath(p)
	if err != nil {
		return nil, err
	}
	ns := ref.Namespace
	if ns == "" {
		ns = defaultNamespace
	}
	if !f.namespaceAllowed(ns, defaultNamespace) {
		return nil, fmt.Errorf("%w: %s", ErrNamespaceNotAllowed, ns)
	}

	key := types.NamespacedName{Namespace: ns, Name: ref.Name}
	var repo sourcev1.GitRepository
	if err := f.client.Get(ctx, key, &repo); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("%w: GitRepository %s not found", ErrNotReady, key)
		}
		return nil, fmt.Errorf("get GitRepository %s: %w", key, err)
	}
	if !apimeta.IsStatusConditionTrue(repo.Status.Conditions, conditionReady) {
		return nil, fmt.Errorf("%w: GitRepository %s is not ready", ErrNotReady, key)
	}
	a := repo.Status.Artifact
	if a == nil || a.URL == "" {
		return nil, fmt.Errorf("%w: GitRepository %s has no artifact", ErrNotReady, key)
	}

	want, err := parseDigest(a.Digest)
	if err != nil {
		return nil, fmt.Errorf("GitRepository %s: %w", key, err)
	}
	data, err := f.download(ctx, a.URL)
	if err != nil {
		return nil, fmt.Errorf("download artifact of GitRepository %s revision %s: %w", key, a.Revision, err)
	}
	got := sha256.Sum256(data)
	if !bytes.Equal(got[:], want) {
		return nil, fmt.Errorf("artifact of GitRepository %s revision %s: digest is sha256:%s, expected %s",
			key, a.Revision, hex.EncodeToString(got[:]), a.Digest)
	}

	fsys, err := extract(bytes.NewReader(data), prefix, f.limits)
	if err != nil {
		return nil, fmt.Errorf("extract artifact of GitRepository %s revision %s: %w", key, a.Revision, err)
	}
	return &Artifact{Revision: a.Revision, Digest: a.Digest, FS: fsys}, nil
}

func (f *fetcher) namespaceAllowed(ns, own string) bool {
	if len(f.allowed) == 0 {
		return ns == own
	}
	return slices.Contains(f.allowed, ns)
}

func parseDigest(d string) ([]byte, error) {
	algo, h, ok := strings.Cut(d, ":")
	if !ok {
		return nil, fmt.Errorf("artifact digest %q has no algorithm", d)
	}
	if algo != "sha256" {
		return nil, fmt.Errorf("artifact digest algorithm %q is not supported", algo)
	}
	b, err := hex.DecodeString(h)
	if err != nil || len(b) != sha256.Size {
		return nil, fmt.Errorf("artifact digest %q is not a sha256 hex digest", d)
	}
	return b, nil
}

func (f *fetcher) download(ctx context.Context, raw string) ([]byte, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("parse artifact URL: %w", err)
	}
	if f.hostOverride != "" {
		u.Host = f.hostOverride
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := f.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("artifact server answered %s", resp.Status)
	}
	if resp.ContentLength > f.maxArtifact {
		return nil, fmt.Errorf("artifact is %d bytes, limit is %d", resp.ContentLength, f.maxArtifact)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, f.maxArtifact+1))
	if err != nil {
		return nil, fmt.Errorf("read artifact: %w", err)
	}
	if int64(len(data)) > f.maxArtifact {
		return nil, fmt.Errorf("artifact exceeds limit of %d bytes", f.maxArtifact)
	}
	return data, nil
}
