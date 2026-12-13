package manifest

import (
	"errors"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

type ImageSpec struct {
	Architecture string          `json:"architecture"`
	Source       ImageSourceSpec `json:"source"`
}

type ImageSourceSpec struct {
	OCI  *OCIImageSource  `json:"oci,omitempty"`
	Disk *DiskImageSource `json:"disk,omitempty"`
}

type RegistryPullAuth struct {
	Username DirectSecretRef `json:"username"`
	Password DirectSecretRef `json:"password"`
}

type OCIImageSource struct {
	Registry   string            `json:"registry"`
	Repository string            `json:"repository"`
	Digest     string            `json:"digest"`
	PullAuth   *RegistryPullAuth `json:"pullAuth,omitempty"`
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
	if !ok || !pinned || !fingerprint.MatchString(digest) || !validRepository(source.Repository) {
		return errors.New("invalid pinned OCI source")
	}
	if source.PullAuth != nil {
		if !source.PullAuth.Username.valid() || !source.PullAuth.Password.valid() {
			return errors.New("OCI pullAuth requires valid username and password secret references")
		}
	}
	source.Registry = origin
	return nil
}

func (source OCIImageSource) NativePublicSource() *ImageSource {
	if source.PullAuth != nil {
		return nil
	}
	return &ImageSource{Type: "image", Protocol: "oci", Server: source.Registry, Alias: source.Repository + "@" + source.Digest}
}

func (spec ImageSpec) normalize() error {
	if !slices.Contains([]string{"x86_64", "aarch64", "armv7l", "i686", "ppc64le", "riscv64", "s390x"}, spec.Architecture) ||
		(spec.Source.OCI == nil) == (spec.Source.Disk == nil) {
		return errors.New("expected a native architecture and exactly one inline source")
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

// ImportImage derives the import inputs from a validated inline source.
func (spec InstanceSpec) ImportImage() (ImageSpec, bool) {
	if spec.Source == nil || spec.Incus.Architecture == nil {
		return ImageSpec{}, false
	}
	return ImageSpec{Architecture: *spec.Incus.Architecture, Source: *spec.Source}, true
}

func (set Set) validateSourceSecrets() error {
	providers, _, err := set.providerReferences()
	if err != nil {
		return err
	}
	for _, item := range set.Instances {
		if item.Spec.Source == nil {
			continue
		}
		source := item.Spec.Source.OCI
		if source == nil || source.PullAuth == nil {
			continue
		}
		for _, ref := range []DirectSecretRef{source.PullAuth.Username, source.PullAuth.Password} {
			if _, ok := providers[MetadataKey{item.Metadata.Project, ref.Provider}]; !ok {
				return invalidDeclaration(InstanceKind, item.Metadata, errors.New("OCI pullAuth must reference a declared same-project SecretProvider"))
			}
			if set.IncusOps != nil && !slices.Contains(set.IncusOps.Spec.BrokerProviders, ref.Provider) {
				return invalidDeclaration(InstanceKind, item.Metadata, errors.New("OCI pullAuth provider must be listed by the IncusOps"))
			}
		}
	}
	return nil
}
