package imageref

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

const digest = "sha256:4f2b3c1d9e8a7b6c5d4e3f2a1b0c9d8e7f6a5b4c3d2e1f0a9b8c7d6e5f4a3b2c"

func TestParse(t *testing.T) {
	tests := []struct {
		name   string
		ref    string
		want   Reference
		pinned string
	}{
		{
			name: "tag only",
			ref:  "ghcr.io/siderolabs/installer:v1.14.7",
			want: Reference{Repository: "ghcr.io/siderolabs/installer", Tag: "v1.14.7"},
		},
		{
			name:   "digest only",
			ref:    "ghcr.io/siderolabs/installer@" + digest,
			want:   Reference{Repository: "ghcr.io/siderolabs/installer", Digest: digest},
			pinned: "ghcr.io/siderolabs/installer@" + digest,
		},
		{
			name:   "tag and digest",
			ref:    "factory.talos.dev/installer/abc123:v1.14.7@" + digest,
			want:   Reference{Repository: "factory.talos.dev/installer/abc123", Tag: "v1.14.7", Digest: digest},
			pinned: "factory.talos.dev/installer/abc123@" + digest,
		},
		{
			name:   "registry with port, tag and digest",
			ref:    "registry.local:5000/talos/installer:v1.14.7@" + digest,
			want:   Reference{Repository: "registry.local:5000/talos/installer", Tag: "v1.14.7", Digest: digest},
			pinned: "registry.local:5000/talos/installer@" + digest,
		},
		{
			name: "registry with port and tag",
			ref:  "registry.local:5000/talos/installer:v1.14.7",
			want: Reference{Repository: "registry.local:5000/talos/installer", Tag: "v1.14.7"},
		},
		{
			name:   "registry with port and digest, no tag",
			ref:    "registry.local:5000/talos/installer@" + digest,
			want:   Reference{Repository: "registry.local:5000/talos/installer", Digest: digest},
			pinned: "registry.local:5000/talos/installer@" + digest,
		},
		{
			name: "no tag",
			ref:  "ghcr.io/siderolabs/installer",
			want: Reference{Repository: "ghcr.io/siderolabs/installer"},
		},
		{
			name: "empty",
			ref:  "",
			want: Reference{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Parse(tt.ref)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.pinned, got.Pinned())
		})
	}
}
