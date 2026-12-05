// Package ocipull stages one scoped, digest-pinned image as an OCI layout.
package ocipull

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/types"

	"github.com/sphr2k/incus-ops/internal/policy"
)

var ErrPull = errors.New("private OCI pull could not be verified")

const (
	maxLayoutBytes   = 2 << 30
	maxMetadataBytes = 4 << 20
	LayoutTag        = "verified"
)

type NetworkPolicy struct {
	// TokenEndpoints names exact HTTPS endpoints that may receive Basic auth.
	TokenEndpoints []string
	// BlobOrigins names HTTPS origins that may serve credential-free redirects.
	BlobOrigins []string
}

// Fetch writes a single platform's verified image to a private, new directory.
// The caller owns cleanup after success. No auth file is created.
func Fetch(ctx context.Context, parent string, target policy.RegistryTarget, credentials policy.RegistryCredentials,
	architecture string, network NetworkPolicy,
) (string, error) {
	transport := &http.Transport{
		ForceAttemptHTTP2: true, TLSHandshakeTimeout: 10 * time.Second, MaxConnsPerHost: 4,
		ResponseHeaderTimeout: 30 * time.Second,
	}
	defer transport.CloseIdleConnections()
	return fetch(ctx, parent, target, credentials, architecture, network, transport)
}

func fetch(ctx context.Context, parent string, target policy.RegistryTarget, credentials policy.RegistryCredentials,
	architecture string, network NetworkPolicy, transport http.RoundTripper,
) (string, error) {
	origin, err := url.Parse(target.Registry)
	platform, valid := platformFor(architecture)
	if err != nil || origin.Scheme != "https" || origin.Hostname() == "" || origin.User != nil ||
		origin.Path != "" || origin.RawQuery != "" || origin.ForceQuery || origin.Fragment != "" ||
		origin.String() != "https://"+strings.ToLower(origin.Host) || !valid ||
		credentials.Username == "" || credentials.Password == "" || strings.Contains(credentials.Username, ":") ||
		len(credentials.Username)+len(credentials.Password) > policy.MaxResolutionBody {
		return "", ErrPull
	}
	reference, err := name.NewDigest(origin.Host+"/"+target.Repository+"@"+target.Digest, name.StrictValidation)
	if err != nil || reference.RegistryStr() != origin.Host || reference.RepositoryStr() != target.Repository {
		return "", ErrPull
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	scope := &scopedTransport{inner: transport, origin: origin.String(), repository: target.Repository, policy: network}
	descriptor, err := remote.Get(reference,
		remote.WithAuth(&authn.Basic{Username: credentials.Username, Password: credentials.Password}),
		remote.WithContext(ctx), remote.WithPlatform(platform), remote.WithTransport(scope),
		remote.WithRetryStatusCodes(), remote.WithRetryPredicate(func(error) bool { return false }))
	if err != nil || descriptor.Digest.String() != target.Digest || !ociDescriptor(descriptor.MediaType) {
		return "", ErrPull
	}
	image, err := descriptor.Image()
	if err != nil || checkImage(image, platform) != nil {
		return "", ErrPull
	}
	path, err := os.MkdirTemp(parent, "oci-image-")
	if err != nil {
		return "", ErrPull
	}
	destination, err := layout.Write(path, empty.Index)
	if err == nil {
		err = destination.AppendImage(image, layout.WithAnnotations(map[string]string{"org.opencontainers.image.ref.name": LayoutTag}))
	}
	if err != nil {
		_ = os.RemoveAll(path)
		return "", ErrPull
	}
	return path, nil
}

func ociDescriptor(media types.MediaType) bool {
	return media == types.OCIManifestSchema1 || media == types.OCIImageIndex
}

func checkImage(image v1.Image, platform v1.Platform) error {
	manifest, err := image.Manifest()
	if err != nil || manifest.MediaType != types.OCIManifestSchema1 ||
		manifest.Config.MediaType != types.OCIConfigJSON || !validDescriptor(manifest.Config, maxMetadataBytes) ||
		len(manifest.Layers) > 128 {
		return ErrPull
	}
	var total int64
	for _, layer := range manifest.Layers {
		if !slices.Contains([]types.MediaType{types.OCILayer, types.OCIUncompressedLayer, types.OCILayerZStd}, layer.MediaType) ||
			!validDescriptor(layer, maxLayoutBytes-total) {
			return ErrPull
		}
		total += layer.Size
	}
	config, err := image.ConfigFile()
	if err != nil || config.OS != platform.OS || config.Architecture != platform.Architecture ||
		(platform.Variant != "" && config.Variant != "" && config.Variant != platform.Variant) {
		return ErrPull
	}
	return nil
}

func validDescriptor(descriptor v1.Descriptor, limit int64) bool {
	return descriptor.Size > 0 && descriptor.Size <= limit && descriptor.Digest.Algorithm == "sha256" &&
		policy.ValidDigest(descriptor.Digest.Hex) && len(descriptor.URLs) == 0 && len(descriptor.Data) == 0
}

func platformFor(architecture string) (v1.Platform, bool) {
	platform := v1.Platform{OS: "linux"}
	switch architecture {
	case "x86_64":
		platform.Architecture = "amd64"
	case "aarch64":
		platform.Architecture = "arm64"
	case "i686":
		platform.Architecture = "386"
	case "armv7l":
		platform.Architecture, platform.Variant = "arm", "v7"
	case "ppc64le", "riscv64", "s390x":
		platform.Architecture = architecture
	default:
		return platform, false
	}
	return platform, true
}
