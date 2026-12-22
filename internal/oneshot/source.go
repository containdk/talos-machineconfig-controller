package oneshot

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"testing/fstest"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
	"github.com/containdk/talos-machineconfig-controller/internal/source"
)

// maxSourceSize bounds what is read into memory when the directory is not
// the one the operator meant.
const maxSourceSize = 64 << 20

// directory is a source.Fetcher over a directory read once, so every pass of
// a run sees the same files even when the checkout changes meanwhile.
type directory struct {
	files    fstest.MapFS
	revision string
}

var _ source.Fetcher = (*directory)(nil)

// readDirectory reads the layout under dir. The revision is a hash of the
// content, not a commit, so an edited file in a checkout never passes for
// the commit it is based on.
func readDirectory(dir string) (*directory, error) {
	d := &directory{files: fstest.MapFS{}}
	h := sha256.New()
	total := 0
	root := os.DirFS(dir)
	err := fs.WalkDir(root, ".", func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p != "." && strings.HasPrefix(e.Name(), ".") {
			if e.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if e.IsDir() {
			return nil
		}
		if !e.Type().IsRegular() {
			return fmt.Errorf("%s is not a regular file", p)
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		if total += int(info.Size()); total > maxSourceSize {
			return fmt.Errorf("the directory holds more than %d bytes", maxSourceSize)
		}
		b, err := fs.ReadFile(root, p)
		if err != nil {
			return err
		}
		d.files[p] = &fstest.MapFile{Data: b, Mode: 0o600}
		// WalkDir is in lexical order, and the lengths keep two different
		// trees from hashing alike.
		_, _ = fmt.Fprintf(h, "%d %s %d\n", len(p), p, len(b))
		_, _ = h.Write(b)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("reading the configuration directory: %w", err)
	}
	d.revision = "local@sha256:" + hex.EncodeToString(h.Sum(nil))
	return d, nil
}

func (d *directory) Fetch(context.Context, v1alpha1.SourceReference, string, string) (*source.Artifact, error) {
	return &source.Artifact{Revision: d.revision, FS: d.files}, nil
}
