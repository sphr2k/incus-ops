package ocipull

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/url"
	"slices"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/types"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

type PublicIdentity struct {
	Fingerprint    string
	PlatformDigest string
	Version        string
	SourceRevision string
}

// ResolvePublicIdentity verifies the selected platform and derives the Incus
// 7.7 native fingerprint without pulling any layer contents.
func ResolvePublicIdentity(ctx context.Context, source manifest.OCIImageSource, architecture string) (PublicIdentity, error) {
	origin, err := url.Parse(source.Registry)
	platform, valid := platformFor(architecture)
	if err != nil || origin.Scheme != "https" || origin.Hostname() == "" || origin.User != nil ||
		origin.Path != "" || origin.RawQuery != "" || origin.ForceQuery || origin.Fragment != "" ||
		!valid || source.PullSecretRef != nil {
		return PublicIdentity{}, errPublicIdentity
	}
	reference, err := name.NewDigest(origin.Host+"/"+source.Repository+"@"+source.Digest, name.StrictValidation)
	if err != nil || reference.RegistryStr() != origin.Host || reference.RepositoryStr() != source.Repository {
		return PublicIdentity{}, errPublicIdentity
	}
	descriptor, err := remote.Get(reference, remote.WithAuth(authn.Anonymous), remote.WithContext(ctx), remote.WithPlatform(platform),
		remote.WithRetryStatusCodes(), remote.WithRetryPredicate(func(error) bool { return false }))
	if err != nil || descriptor.Digest.String() != source.Digest ||
		len(descriptor.Manifest) > maxMetadataBytes || (!descriptor.MediaType.IsImage() && !descriptor.MediaType.IsIndex()) {
		return PublicIdentity{}, errPublicIdentity
	}
	expected := descriptor.Digest
	if descriptor.MediaType.IsIndex() {
		index, err := descriptor.ImageIndex()
		if err != nil {
			return PublicIdentity{}, errPublicIdentity
		}
		list, err := index.IndexManifest()
		if err != nil {
			return PublicIdentity{}, errPublicIdentity
		}
		expected, err = selectPlatform(list, platform)
		if err != nil {
			return PublicIdentity{}, err
		}
	}
	image, err := descriptor.Image()
	if err != nil {
		return PublicIdentity{}, errPublicIdentity
	}
	actual, err := image.Digest()
	if err != nil || actual != expected {
		return PublicIdentity{}, errPublicIdentity
	}
	content, err := image.Manifest()
	if err != nil || !content.MediaType.IsImage() || len(content.Layers) > 128 ||
		!content.Config.MediaType.IsConfig() ||
		!validDescriptor(content.Config, maxMetadataBytes) {
		return PublicIdentity{}, errPublicIdentity
	}
	for _, layer := range content.Layers {
		if !slices.Contains([]types.MediaType{types.OCILayer, types.OCIUncompressedLayer, types.OCILayerZStd, types.DockerLayer}, layer.MediaType) ||
			!validDescriptor(layer, maxLayoutBytes) {
			return PublicIdentity{}, errPublicIdentity
		}
	}
	config, err := image.ConfigFile()
	if err != nil || config.OS != platform.OS || config.Architecture != platform.Architecture ||
		(platform.Variant != "" && config.Variant != "" && config.Variant != platform.Variant) {
		return PublicIdentity{}, errPublicIdentity
	}
	return PublicIdentity{
		Fingerprint:    incusFingerprint(source.Digest, content.Layers),
		PlatformDigest: actual.String(),
		Version:        config.Config.Labels["org.opencontainers.image.version"],
		SourceRevision: config.Config.Labels["org.opencontainers.image.revision"],
	}, nil
}

var errPublicIdentity = errors.New("public OCI release identity could not be verified")

func selectPlatform(index *v1.IndexManifest, platform v1.Platform) (v1.Hash, error) {
	var result v1.Hash
	for _, child := range index.Manifests {
		if child.Platform == nil || child.Platform.OS != platform.OS || child.Platform.Architecture != platform.Architecture ||
			(platform.Variant != "" && child.Platform.Variant != platform.Variant) {
			continue
		}
		if result.Algorithm != "" || !child.MediaType.IsImage() || !validDescriptor(child, maxMetadataBytes) {
			return v1.Hash{}, errPublicIdentity
		}
		result = child.Digest
	}
	if result.Algorithm == "" {
		return v1.Hash{}, errPublicIdentity
	}
	return result, nil
}

// Incus 7.7 uses the digest from the original Skopeo inspect request (the
// index when pinned to an index) and the ordered layers of the child image.
// https://github.com/lxc/incus/blob/v7.7.0/client/oci_images.go
func incusFingerprint(digest string, layers []v1.Descriptor) string {
	hash := sha256.New()
	_, _ = io.WriteString(hash, digest)
	for _, layer := range layers {
		_, _ = io.WriteString(hash, layer.Digest.String())
	}
	return hex.EncodeToString(hash.Sum(nil))
}
