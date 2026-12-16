package manifest

import (
	"errors"
	"time"

	"github.com/sphr2k/incus-ops/internal/policy"
)

type providerKey struct {
	provider MetadataKey
	filename string
}

// providerReferences validates all SecretProviders and marks every purpose-bound
// {provider, key} referenced by OCIImageSource.pullAuth and DNSProvider.cloudflare.tokenRef
// as protected against workload Configuration access (with no exceptions).
// Management credentials are not declared: they live in the reserved credentials
// layout (ADR-044), and no provider may name an ops- volume.
func (set Set) providerReferences() (map[MetadataKey]SecretProviderSpec, map[providerKey]bool, error) {
	providers := make(map[MetadataKey]SecretProviderSpec, len(set.Providers))
	dirs := make(map[[3]string]bool)
	for _, item := range set.Providers {
		key := MetadataKey{item.Metadata.Project, item.Metadata.Name}
		if _, exists := providers[key]; exists || ManagementName(key.Name) {
			return nil, nil, errors.New("duplicate or reserved SecretProvider identity")
		}
		providers[key] = item.Spec
		if provider := item.Spec.Doppler; provider != nil && (!policy.ValidFileKey(key.Name) || set.IncusOps != nil && key.Project != set.IncusOps.Metadata.Project) {
			// A Doppler token is read by provider name from the deployment's layout.
			return nil, nil, errors.New("a Doppler provider must belong to the deployment project and have a name of at most 128 characters")
		}
		if local := item.Spec.LocalFile; local != nil {
			dir := [3]string{key.Project, local.Volume, local.Directory}
			if dirs[dir] {
				return nil, nil, errors.New("duplicate local credential directory")
			}
			dirs[dir] = true
		}
	}

	protected := make(map[providerKey]bool)
	protectAllAliases := func(owner MetadataKey, keyName string) {
		p := providers[owner]
		protected[providerKey{owner, keyName}] = true
		for alias, candidate := range providers {
			if alias != owner && sameDopplerConfig(candidate, p) {
				protected[providerKey{alias, keyName}] = true
			}
		}
	}

	if set.IncusOps != nil {
		project := set.IncusOps.Metadata.Project
		for _, alias := range set.IncusOps.Spec.BrokerProviders {
			if _, exists := providers[MetadataKey{project, alias}]; !exists {
				return nil, nil, errors.New("management broker provider must be declared in the same project")
			}
		}
	}

	isProtected := func(owner MetadataKey, keyName string) bool {
		return protected[providerKey{owner, keyName}]
	}

	// OCIImageSource.pullAuth keys are strictly protected from workload reuse.
	for _, inst := range set.Instances {
		if inst.Spec.Source == nil || inst.Spec.Source.OCI == nil || inst.Spec.Source.OCI.PullAuth == nil {
			continue
		}
		auth := inst.Spec.Source.OCI.PullAuth
		for _, ref := range []DirectSecretRef{auth.Username, auth.Password} {
			owner := MetadataKey{inst.Metadata.Project, ref.Provider}
			if _, exists := providers[owner]; !exists {
				return nil, nil, errors.New("OCI pullAuth requires a declared same-project SecretProvider")
			}
			protectAllAliases(owner, ref.Key)
		}
	}

	// DNSProvider.cloudflare.tokenRef cannot reuse registry credentials, and
	// its key is strictly protected from workload reuse.
	for _, dns := range set.DNSProviders {
		if dns.Spec.Cloudflare == nil {
			continue
		}
		ref := dns.Spec.Cloudflare.TokenRef
		owner := MetadataKey{dns.Metadata.Project, ref.Provider}
		if _, exists := providers[owner]; !exists {
			return nil, nil, errors.New("DNSProvider tokenRef requires a declared same-project SecretProvider")
		}
		if isProtected(owner, ref.Key) {
			return nil, nil, errors.New("DNS credential cannot reuse a protected registry credential")
		}
		protectAllAliases(owner, ref.Key)
	}

	return providers, protected, nil
}

func sameDopplerConfig(left, right SecretProviderSpec) bool {
	return left.Doppler != nil && right.Doppler != nil &&
		left.Doppler.Project == right.Doppler.Project && left.Doppler.Config == right.Doppler.Config
}

func compileDirectProjection(project string, ref DirectSecretRef, encoding string,
	providers map[MetadataKey]SecretProviderSpec,
) (policy.Projection, error) {
	owner := MetadataKey{project, ref.Provider}
	provider, exists := providers[owner]
	if !exists {
		return policy.Projection{}, errors.New("secretRef must select a declared same-project SecretProvider")
	}
	projection := policy.Projection{
		Key:      ref.Key,
		Pointer:  ref.Pointer,
		Encoding: encoding,
	}
	if local := provider.LocalFile; local != nil {
		value := policy.LocalSource(*local)
		projection.Source.LocalFile = &value
	}
	if doppler := provider.Doppler; doppler != nil {
		maxAge, _ := time.ParseDuration(provider.MaxAge)
		projection.Source.Doppler = &policy.DopplerSource{
			Project: doppler.Project, Config: doppler.Config, MaxAge: maxAge, Provider: ref.Provider,
		}
	}
	if _, err := projection.Plan(); err != nil {
		return policy.Projection{}, err
	}
	return projection, nil
}

// DopplerSources lists every declared Doppler provider. Its token is read from
// the credentials layout by the provider's name (ADR-044).
func (set Set) DopplerSources() []policy.DopplerSource {
	var sources []policy.DopplerSource
	for _, provider := range set.Providers {
		doppler := provider.Spec.Doppler
		if doppler == nil {
			continue
		}
		sources = append(sources, policy.DopplerSource{Project: doppler.Project, Config: doppler.Config,
			Provider: provider.Metadata.Name})
	}
	return sources
}

// ProtectedCredentials is the one definition of which provider material is
// purpose-bound and therefore never available to a workload: every ops- volume
// (the management credentials and the Doppler tokens among them), registry pull
// credentials and DNS tokens. Admission rejects a Configuration that selects
// one; the material authority refuses to resolve one. Both consult this model,
// each at its own trust seam.
//
// It is keyed by what a source reads, not by the provider alias, so an
// equivalent alias of the same directory or Doppler config is covered.
type ProtectedCredentials struct {
	// everything is set when the declaration itself is invalid: nothing can
	// then be shown to be unprotected.
	everything bool
	keys       map[[2]string]bool
}

// Protects reports whether key of source is purpose-bound.
func (p ProtectedCredentials) Protects(source policy.ProviderSource, key string) bool {
	if p.everything {
		return true
	}
	canonical := source.Canonical()
	if canonical == "" {
		return false
	}
	// Every ops- volume belongs to incus-ops.
	if source.LocalFile != nil && ManagementName(source.LocalFile.Volume) {
		return true
	}
	return p.keys[[2]string{canonical, key}]
}

// ProtectedCredentials compiles the protection model from the same rules
// admission enforces.
func (set Set) ProtectedCredentials() ProtectedCredentials {
	providers, protected, err := set.providerReferences()
	if err != nil {
		return ProtectedCredentials{everything: true}
	}
	result := ProtectedCredentials{keys: map[[2]string]bool{}}
	for entry := range protected {
		spec := providers[entry.provider]
		var source policy.ProviderSource
		switch {
		case spec.LocalFile != nil:
			local := policy.LocalSource(*spec.LocalFile)
			source.LocalFile = &local
		case spec.Doppler != nil:
			source.Doppler = &policy.DopplerSource{Project: spec.Doppler.Project, Config: spec.Doppler.Config}
		default:
			continue
		}
		result.keys[[2]string{source.Canonical(), entry.filename}] = true
	}
	return result
}
