// Package imageref splits container image references into repository, tag
// and digest.
package imageref

import "strings"

// Reference is a container image reference split into its parts. Tag and
// Digest are empty when the reference does not name them.
type Reference struct {
	Repository string
	Tag        string
	Digest     string
}

// Parse splits an image reference of the form repository[:tag][@digest]. The
// repository may carry a registry with a port, such as registry:5000/installer.
func Parse(ref string) Reference {
	var r Reference
	if i := strings.LastIndex(ref, "@"); i >= 0 {
		ref, r.Digest = ref[:i], ref[i+1:]
	}
	// A colon after the last slash separates the tag; one before it is a
	// registry port.
	if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
		ref, r.Tag = ref[:i], ref[i+1:]
	}
	r.Repository = ref
	return r
}

// Pinned returns repository@digest, or "" when the reference has no digest.
//
// Talos stores a pulled image under repository@digest and looks an install up
// by the exact reference it was given, so repository:tag@digest is not found
// after the pull.
func (r Reference) Pinned() string {
	if r.Digest == "" || r.Repository == "" {
		return ""
	}
	return r.Repository + "@" + r.Digest
}
