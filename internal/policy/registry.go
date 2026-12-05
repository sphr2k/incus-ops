package policy

import (
	"net/url"
	"slices"
	"strings"
)

// RegistryTarget identifies one authorized pull in the active Git snapshot.
type RegistryTarget struct {
	Project string `json:"project"`
	// Image is the Instance name for inline sources. The wire key is kept for existing broker state.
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

// CheckRegistryIsolation prevents workload projections from selecting registry
// inputs. A legacy raw Doppler key has no source metadata, so it may not
// select a known registry input in the same manifest project.
func CheckRegistryIsolation(grants []RegistryGrant, bindings []Binding) error {
	type input struct {
		source ProviderSource
		name   string
	}
	protected := make(map[string][]input)
	for _, grant := range grants {
		for _, projection := range []Projection{grant.Username, grant.Password} {
			plan, err := projection.Plan()
			if err != nil {
				return ErrMalformed
			}
			for _, key := range plan.Keys {
				project := grant.Target.Project
				protected[project] = append(protected[project], input{source: projection.Source, name: key})
			}
		}
	}
	for _, binding := range bindings {
		inputs := protected[binding.Project]
		if len(inputs) == 0 {
			continue
		}
		for _, mapping := range []map[string]string{binding.Env, binding.Files} {
			for _, selector := range mapping {
				projection, ok := binding.Outputs[selector]
				if !ok {
					projection.Key = selector
				}
				plan, err := projection.Plan()
				if err != nil {
					return ErrMalformed
				}
				for _, item := range inputs {
					if !slices.Contains(plan.Keys, item.name) {
						continue
					}
					if sameRegistryInputSource(projection.Source, item.source) {
						return ErrMalformed
					}
				}
			}
		}
	}
	return nil
}

func sameRegistryInputSource(workload, registry ProviderSource) bool {
	if registry.Doppler != nil {
		return workload.LocalFile == nil && (workload.Doppler == nil ||
			(workload.Doppler.Project == registry.Doppler.Project && workload.Doppler.Config == registry.Doppler.Config))
	}
	return registry.LocalFile != nil && workload.LocalFile != nil &&
		workload.LocalFile.Volume == registry.LocalFile.Volume && workload.LocalFile.Directory == registry.LocalFile.Directory
}
