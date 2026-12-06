package ocipull

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/types"
)

func TestSelectPlatformAndIncusFingerprint(t *testing.T) {
	amd64 := v1.Platform{OS: "linux", Architecture: "amd64"}
	arm64 := v1.Platform{OS: "linux", Architecture: "arm64"}
	descriptor := func(d string, platform *v1.Platform) v1.Descriptor {
		return v1.Descriptor{MediaType: types.OCIManifestSchema1, Platform: platform, Digest: v1.Hash{Algorithm: "sha256", Hex: strings.Repeat(d, 64)}, Size: 128}
	}
	first, second := descriptor("a", &amd64), descriptor("b", &arm64)
	index := &v1.IndexManifest{Manifests: []v1.Descriptor{first, second, descriptor("c", nil)}}
	if got, err := selectPlatform(index, arm64); err != nil || got != second.Digest {
		t.Fatalf("arm64 child = %v, %v", got, err)
	}
	index.Manifests = append(index.Manifests, descriptor("d", &arm64))
	if _, err := selectPlatform(index, arm64); err == nil {
		t.Fatal("an ambiguous platform was accepted")
	}
	if _, err := selectPlatform(index, v1.Platform{OS: "linux", Architecture: "386"}); err == nil {
		t.Fatal("a missing platform was accepted")
	}
	pin := "sha256:" + strings.Repeat("e", 64)
	layers := []v1.Descriptor{first, second}
	want := fmt.Sprintf("%x", sha256.Sum256([]byte(pin+first.Digest.String()+second.Digest.String())))
	if got := incusFingerprint(pin, layers); got != want {
		t.Fatalf("fingerprint = %s, want %s", got, want)
	}
	if incusFingerprint(second.Digest.String(), layers) == want {
		t.Fatal("index and platform manifest accidentally share a native fingerprint")
	}
}
