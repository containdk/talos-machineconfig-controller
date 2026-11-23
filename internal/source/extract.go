package source

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"testing/fstest"
)

// ErrUnsafeArchive means the archive holds an entry the controller refuses to
// read: an absolute or escaping path, a link, a device or a duplicate.
var ErrUnsafeArchive = errors.New("unsafe archive")

// ErrPathNotFound means the requested path holds no files in the artifact.
var ErrPathNotFound = errors.New("path not found in artifact")

type extractLimits struct {
	maxBytes int64
	maxFiles int
}

// cleanPath returns p cleaned and relative, "." for the root. It refuses an
// absolute path and any ".." component, before or after cleaning.
func cleanPath(p string) (string, error) {
	if strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("%w: absolute path %q", ErrUnsafeArchive, p)
	}
	for seg := range strings.SplitSeq(p, "/") {
		if seg == ".." {
			return "", fmt.Errorf("%w: path %q escapes the root", ErrUnsafeArchive, p)
		}
	}
	return path.Clean("./" + p), nil
}

// extract reads a tar.gz and returns the regular files under prefix, with
// names relative to prefix. Any unsafe entry fails the whole archive, also one
// outside prefix: a single bad entry means the artifact cannot be trusted.
func extract(r io.Reader, prefix string, lim extractLimits) (fstest.MapFS, error) {
	prefix, err := cleanPath(prefix)
	if err != nil {
		return nil, err
	}
	gz, err := gzip.NewReader(r)
	if err != nil {
		return nil, fmt.Errorf("open gzip: %w", err)
	}
	defer gz.Close()

	out := fstest.MapFS{}
	seen := map[string]struct{}{}
	var total int64
	entries := 0
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read tar: %w", err)
		}
		entries++
		if entries > lim.maxFiles {
			return nil, fmt.Errorf("archive has more than %d entries", lim.maxFiles)
		}

		name, err := cleanPath(hdr.Name)
		if err != nil {
			return nil, err
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			continue
		case tar.TypeXGlobalHeader:
			// git archive writes the commit id as a global PAX header.
			continue
		case tar.TypeReg, tar.TypeRegA: //nolint:staticcheck // old writers still emit TypeRegA.
		case tar.TypeSymlink, tar.TypeLink:
			return nil, fmt.Errorf("%w: link %q", ErrUnsafeArchive, name)
		default:
			return nil, fmt.Errorf("%w: entry %q has type %q", ErrUnsafeArchive, name, hdr.Typeflag)
		}

		if name == "." {
			return nil, fmt.Errorf("%w: regular file with empty name", ErrUnsafeArchive)
		}
		if _, dup := seen[name]; dup {
			return nil, fmt.Errorf("%w: duplicate entry %q", ErrUnsafeArchive, name)
		}
		seen[name] = struct{}{}

		if hdr.Size < 0 {
			return nil, fmt.Errorf("%w: entry %q has negative size", ErrUnsafeArchive, name)
		}
		total += hdr.Size
		if total > lim.maxBytes {
			return nil, fmt.Errorf("archive extracts to more than %d bytes", lim.maxBytes)
		}

		rel, ok := under(prefix, name)
		if !ok {
			continue
		}
		data, err := io.ReadAll(io.LimitReader(tr, hdr.Size))
		if err != nil {
			return nil, fmt.Errorf("read %q: %w", name, err)
		}
		out[rel] = &fstest.MapFile{Data: data, Mode: 0o444}
	}
	if prefix != "." && len(out) == 0 {
		return nil, fmt.Errorf("%w: %q", ErrPathNotFound, prefix)
	}
	return out, nil
}

func under(prefix, name string) (string, bool) {
	if prefix == "." {
		return name, true
	}
	rel, ok := strings.CutPrefix(name, prefix+"/")
	return rel, ok && rel != ""
}
