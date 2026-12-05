package policy

import (
	"net/url"
	"strings"
)

// RegistryTarget identifies one authorized pull in the active Git snapshot.
type RegistryTarget struct {
	Project    string `json:"project"`
	Image      string `json:"image"`
	Secret     string `json:"secret"`
	Registry   string `json:"registry"`
	Repository string `json:"repository"`
	Digest     string `json:"digest"`
}

type RegistryGrant struct {
	Target        RegistryTarget `json:"target"`
	AuthorizeOnly bool           `json:"authorizeOnly,omitempty"`
	Username      Projection     `json:"username"`
	Password      Projection     `json:"password"`
}

func (target RegistryTarget) valid() bool {
	origin, err := url.Parse(target.Registry)
	if err != nil || origin.Scheme != "https" || origin.Hostname() == "" || origin.User != nil ||
		origin.Path != "" || origin.RawQuery != "" || origin.ForceQuery || origin.Fragment != "" ||
		strings.ContainsAny(target.Registry, "?#\\") {
		return false
	}
	digest, pinned := strings.CutPrefix(target.Digest, "sha256:")
	return ValidFileKey(target.Project) && ValidFileKey(target.Image) && ValidFileKey(target.Secret) &&
		target.Repository != "" && len(target.Repository) <= 255 && !strings.ContainsAny(target.Repository, "?#@\\:") &&
		pinned && ValidDigest(digest)
}

func (grant RegistryGrant) Validate() error {
	if !grant.Target.valid() {
		return ErrMalformed
	}
	source := grant.Username.Source
	if (source.Doppler == nil) == (source.LocalFile == nil) ||
		(source.Doppler == nil) != (grant.Password.Source.Doppler == nil) ||
		(source.LocalFile == nil) != (grant.Password.Source.LocalFile == nil) {
		return ErrMalformed
	}
	if source.Doppler != nil && *source.Doppler != *grant.Password.Source.Doppler ||
		source.LocalFile != nil && *source.LocalFile != *grant.Password.Source.LocalFile {
		return ErrMalformed
	}
	for _, projection := range []Projection{grant.Username, grant.Password} {
		if _, err := projection.Plan(); err != nil {
			return ErrMalformed
		}
	}
	return nil
}

// RegistryRequest is accepted only on the private management socket.
type RegistryRequest struct {
	Revision      Revision       `json:"revision"`
	Target        RegistryTarget `json:"target"`
	AuthorizeOnly bool           `json:"authorizeOnly,omitempty"`
}

const RegistryPath = "/v1/registry-auth"
const RegistrySocket = "registry.sock"

type RegistryCredentials struct {
	Username string `json:"username"`
	Password string `json:"password"`
}
