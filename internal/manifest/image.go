package manifest

import (
	"errors"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/lxc/incus/v7/shared/api"
)

type Image = Object[ImageSpec]

type ImageSpec struct {
	Architecture string          `json:"architecture"`
	Source       ImageSourceSpec `json:"source"`
}

type ImageSourceSpec struct {
	OCI  *OCIImageSource  `json:"oci,omitempty"`
	Disk *DiskImageSource `json:"disk,omitempty"`
}

type OCIImageSource struct {
	Registry      string          `json:"registry"`
	Repository    string          `json:"repository"`
	Digest        string          `json:"digest"`
	PullSecretRef *NamedReference `json:"pullSecretRef,omitempty"`
}

type DiskImageSource struct {
	URL         string `json:"url"`
	Format      string `json:"format"`
	Compression string `json:"compression"`
	SHA256      string `json:"sha256"`
}

var repositoryPart = regexp.MustCompile(`^[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*$`)

func validRepository(repository string) bool {
	if len(repository) > 255 {
		return false
	}
	for _, part := range strings.Split(repository, "/") {
		if !repositoryPart.MatchString(part) {
			return false
		}
	}
	return true
}

func httpsURL(raw string) (*url.URL, bool) {
	parsed, err := url.Parse(raw)
	return parsed, err == nil && parsed.Scheme == "https" && parsed.Hostname() != "" &&
		parsed.User == nil && parsed.RawQuery == "" && !parsed.ForceQuery && parsed.Fragment == "" &&
		!strings.ContainsAny(raw, "?#\\")
}

func registryOrigin(raw string) (string, bool) {
	parsed, ok := httpsURL(raw)
	if !ok || parsed.Path != "" || strings.HasSuffix(parsed.Host, ":") {
		return "", false
	}
	port := parsed.Port()
	host := strings.ToLower(parsed.Hostname())
	// Scoped registry credentials must stay on the exact HTTPS origin.
	if strings.Contains(host, "%") {
		return "", false
	}
	if port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return "", false
		}
		if n != 443 {
			return "https://" + net.JoinHostPort(host, strconv.FormatUint(n, 10)), true
		}
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return "https://" + host, true
}

func (source *OCIImageSource) normalize() error {
	origin, ok := registryOrigin(source.Registry)
	digest, pinned := strings.CutPrefix(source.Digest, "sha256:")
	if !ok || !pinned || !fingerprint.MatchString(digest) || !validRepository(source.Repository) ||
		(source.PullSecretRef != nil && !validName(source.PullSecretRef.Name)) {
		return errors.New("invalid pinned OCI source")
	}
	source.Registry = origin
	return nil
}

func (source OCIImageSource) NativePublicSource() *ImageSource {
	if source.PullSecretRef != nil {
		return nil
	}
	return &ImageSource{Type: "image", Protocol: "oci", Server: source.Registry, Alias: source.Repository + "@" + source.Digest}
}

func (spec ImageSpec) normalize() error {
	if !slices.Contains([]string{"x86_64", "aarch64", "armv7l", "i686", "ppc64le", "riscv64", "s390x"}, spec.Architecture) ||
		(spec.Source.OCI == nil) == (spec.Source.Disk == nil) {
		return errors.New("expected a native architecture and exactly one Image source")
	}
	if spec.Source.OCI != nil {
		return spec.Source.OCI.normalize()
	}
	disk := spec.Source.Disk
	parsed, ok := httpsURL(disk.URL)
	if !ok || parsed.Path == "" || disk.Format != "qcow2" || (disk.Compression != "none" && disk.Compression != "xz") ||
		!fingerprint.MatchString(disk.SHA256) {
		return errors.New("expected a pinned HTTPS QCOW2 disk")
	}
	return nil
}

func (set Set) ValidateImageReferences() (map[MetadataKey]ImageSpec, error) {
	images := make(map[MetadataKey]ImageSpec, len(set.Images))
	secrets := make(map[MetadataKey]SecretSpec, len(set.Secrets))
	for _, item := range set.Secrets {
		secrets[MetadataKey{item.Metadata.Project, item.Metadata.Name}] = item.Spec
	}
	for _, item := range set.Images {
		key := MetadataKey{item.Metadata.Project, item.Metadata.Name}
		if _, exists := images[key]; exists || ManagementName(key.Name) {
			return nil, errors.New("duplicate or reserved Image identity")
		}
		if source := item.Spec.Source.OCI; source != nil && source.PullSecretRef != nil {
			secret := secrets[MetadataKey{key.Project, source.PullSecretRef.Name}]
			if secret.Type != "RegistryAuth" || secret.Scope == nil || secret.Scope.Registry != source.Registry ||
				!slices.Contains(secret.Scope.Repositories, source.Repository) {
				return nil, errors.New("OCI pull must reference a RegistryAuth Secret in scope")
			}
			if set.Management != nil && !slices.Contains(set.Management.Spec.BrokerProviders, secret.Provider) {
				return nil, errors.New("RegistryAuth Secret provider must be listed by the ManagementDeployment")
			}
		}
		images[key] = item.Spec
	}
	for _, item := range set.Instances {
		if item.Spec.ImageRef == nil {
			continue
		}
		image, present := images[MetadataKey{item.Metadata.Project, item.Spec.ImageRef.Name}]
		if !present || (item.Spec.Incus.Architecture != nil && *item.Spec.Incus.Architecture != image.Architecture) {
			return nil, errors.New("imageRef requires a same-project Image with matching architecture")
		}
		if image.Source.Disk != nil {
			if item.Spec.Incus.Type != api.InstanceTypeVM || item.Spec.RootLifecycle != "Persistent" ||
				item.Spec.UpdatePolicy != "Manual" || item.Spec.Incus.Architecture == nil {
				return nil, errors.New("a disk Image requires a persistent, manual-update VM with explicit architecture")
			}
		} else if item.Spec.Incus.Type != api.InstanceTypeContainer {
			return nil, errors.New("an OCI Image requires a container")
		}
	}
	return images, nil
}
