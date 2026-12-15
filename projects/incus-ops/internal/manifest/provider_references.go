package manifest

import (
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/sphr2k/incus-ops/internal/policy"
)

type providerKey struct {
	provider MetadataKey
	filename string
}

// providerReferences validates all SecretProviders and marks every purpose-bound
// {provider, key} referenced by IncusOps.credentials, SecretProvider.doppler.tokenRef,
// OCIImageSource.pullAuth, and DNSProvider.cloudflare.tokenRef as protected against
// workload Configuration access (with no exceptions).
func (set Set) providerReferences() (map[MetadataKey]SecretProviderSpec, map[providerKey]bool, error) {
	providers := make(map[MetadataKey]SecretProviderSpec, len(set.Providers))
	dirs := make(map[[3]string]bool)
	for _, item := range set.Providers {
		key := MetadataKey{item.Metadata.Project, item.Metadata.Name}
		if _, exists := providers[key]; exists || ManagementName(key.Name) {
			return nil, nil, errors.New("duplicate or reserved SecretProvider identity")
		}
		providers[key] = item.Spec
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
	protectLocal := func(project string, ref DirectSecretRef) bool {
		if !ref.validDirect() {
			return false
		}
		owner := MetadataKey{project, ref.Provider}
		p, exists := providers[owner]
		if !exists || p.Type != "localFile" {
			return false
		}
		key := providerKey{owner, ref.Key}
		if protected[key] {
			return false
		}
		protected[key] = true
		return true
	}

	// The legacy management declarations name the localFile providers of the
	// migration source (ADR-044). Only these may live on a reserved volume.
	legacy := make(map[MetadataKey]bool)
	for key, provider := range providers {
		if provider.Doppler != nil && (!policy.ValidFileKey(key.Name) || set.IncusOps != nil && key.Project != set.IncusOps.Metadata.Project) {
			// A Doppler token is read by provider name from the deployment's layout.
			return nil, nil, errors.New("a Doppler provider must belong to the deployment project and have a name of at most 128 characters")
		}
		if provider.Doppler != nil && provider.Doppler.TokenRef != nil {
			if !protectLocal(key.Project, *provider.Doppler.TokenRef) {
				return nil, nil, errors.New("the Doppler tokenRef must select a direct same-project localFile key")
			}
			legacy[MetadataKey{key.Project, provider.Doppler.TokenRef.Provider}] = true
		}
	}

	if set.IncusOps != nil {
		project := set.IncusOps.Metadata.Project
		managementVolumes := make(map[string]bool)
		if credentials := set.IncusOps.Spec.Credentials; credentials != nil {
			if !protectLocal(project, credentials.IncusClientCertificate) || !protectLocal(project, credentials.IncusClientKey) ||
				(credentials.GitToken != nil && !protectLocal(project, *credentials.GitToken)) {
				return nil, nil, errors.New("management credentials must select direct same-project localFile keys")
			}
			refs := []DirectSecretRef{credentials.IncusClientCertificate, credentials.IncusClientKey}
			if credentials.GitToken != nil {
				refs = append(refs, *credentials.GitToken)
			}
			for _, ref := range refs {
				legacy[MetadataKey{project, ref.Provider}] = true
				managementVolumes[providers[MetadataKey{project, ref.Provider}].LocalFile.Volume] = true
			}
		}
		for _, alias := range set.IncusOps.Spec.BrokerProviders {
			provider, exists := providers[MetadataKey{project, alias}]
			if !exists {
				return nil, nil, errors.New("management broker provider must be declared in the same project")
			}
			if provider.LocalFile != nil && managementVolumes[provider.LocalFile.Volume] {
				return nil, nil, errors.New("a broker provider cannot access a reconciler credential volume")
			}
		}
		for key, provider := range providers {
			if key.Project != project {
				continue
			}
			if provider.LocalFile != nil && managementVolumes[provider.LocalFile.Volume] {
				protected[providerKey{provider: key}] = true
			}
			if provider.Doppler != nil && provider.Doppler.TokenRef != nil {
				file := providers[MetadataKey{project, provider.Doppler.TokenRef.Provider}].LocalFile
				if file != nil && managementVolumes[file.Volume] {
					return nil, nil, errors.New("a Doppler provider cannot access a management credential volume")
				}
			}
		}
	}

	// Every ops- volume belongs to incus-ops. A localFile provider may name one
	// only as a legacy migration source, and such a provider is protected as a
	// whole: no Configuration, registry or DNS reference can select it.
	for key, provider := range providers {
		if provider.LocalFile != nil && ManagementName(provider.LocalFile.Volume) {
			if !legacy[key] {
				return nil, nil, errors.New("an ops- volume is reserved for incus-ops and only a legacy management credential may name it")
			}
			protected[providerKey{provider: key}] = true
		}
	}

	isProtected := func(owner MetadataKey, keyName string) bool {
		return protected[providerKey{provider: owner}] || protected[providerKey{owner, keyName}]
	}

	// OCIImageSource.pullAuth cannot reuse management/bootstrap credentials,
	// and its keys are strictly protected from workload reuse.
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
			if isProtected(owner, ref.Key) {
				return nil, nil, errors.New("registry credentials cannot reuse a protected management credential")
			}
		}
	}
	for _, inst := range set.Instances {
		if inst.Spec.Source == nil || inst.Spec.Source.OCI == nil || inst.Spec.Source.OCI.PullAuth == nil {
			continue
		}
		auth := inst.Spec.Source.OCI.PullAuth
		for _, ref := range []DirectSecretRef{auth.Username, auth.Password} {
			protectAllAliases(MetadataKey{inst.Metadata.Project, ref.Provider}, ref.Key)
		}
	}

	// DNSProvider.cloudflare.tokenRef cannot reuse management/bootstrap/registry
	// credentials, and its key is strictly protected from workload reuse.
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
			return nil, nil, errors.New("DNS credential cannot reuse a protected management or registry credential")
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

// ProviderCredentialVolumes lists the volumes that hold the credentials of the
// management's broker providers: a localFile provider's own volume, or the
// volume of a Doppler provider's token. Role hashes of earlier releases are
// computed over the mounts this selects, so it keeps its definition.
func (set Set) ProviderCredentialVolumes() []string {
	if set.IncusOps == nil {
		return nil
	}
	local := func(project, name string) *LocalFileSpec {
		for _, provider := range set.Providers {
			if provider.Metadata.Name == name && provider.Metadata.Project == project {
				return provider.Spec.LocalFile
			}
		}
		return nil
	}
	volumes := map[string]bool{}
	for _, name := range set.IncusOps.Spec.BrokerProviders {
		for _, provider := range set.Providers {
			if provider.Metadata.Name != name || provider.Metadata.Project != set.IncusOps.Metadata.Project {
				continue
			}
			source := provider.Spec.LocalFile
			if doppler := provider.Spec.Doppler; doppler != nil {
				source = nil
				if doppler.TokenRef != nil {
					source = local(provider.Metadata.Project, doppler.TokenRef.Provider)
				}
			}
			if source != nil {
				volumes[source.Volume] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(volumes))
}

// LegacyCredentialVolumes lists the volumes that the legacy management
// declarations mount into the reconciler: the volumes of the Incus client and
// Git credentials, and the token volumes of the broker's Doppler providers.
// A handoff into the fixed layout copies their files and mounts none of them.
func (set Set) LegacyCredentialVolumes() []string {
	if set.IncusOps == nil {
		return nil
	}
	project := set.IncusOps.Metadata.Project
	local := func(name string) *LocalFileSpec {
		for _, provider := range set.Providers {
			if provider.Metadata.Project == project && provider.Metadata.Name == name {
				return provider.Spec.LocalFile
			}
		}
		return nil
	}
	volumes := make(map[string]bool)
	add := func(name string) {
		if file := local(name); file != nil {
			volumes[file.Volume] = true
		}
	}
	if creds := set.IncusOps.Spec.Credentials; creds != nil {
		add(creds.IncusClientCertificate.Provider)
		add(creds.IncusClientKey.Provider)
		if creds.GitToken != nil {
			add(creds.GitToken.Provider)
		}
	}
	for _, name := range set.IncusOps.Spec.BrokerProviders {
		for _, provider := range set.Providers {
			if doppler := provider.Spec.Doppler; provider.Metadata.Project == project && provider.Metadata.Name == name &&
				doppler != nil && doppler.TokenRef != nil {
				add(doppler.TokenRef.Provider)
			}
		}
	}
	return slices.Sorted(maps.Keys(volumes))
}

// ProtectedCredentials is the one definition of which provider material is
// purpose-bound and therefore never available to a workload: management
// credentials and everything else on their volumes, provider tokens, registry
// pull credentials and DNS tokens. Admission rejects a Configuration that
// selects one; the material authority refuses to resolve one. Both consult
// this model, each at its own trust seam.
//
// It is keyed by what a source reads, not by the provider alias, so an
// equivalent alias of the same directory or Doppler config is covered.
type ProtectedCredentials struct {
	// everything is set when the declaration itself is invalid: nothing can
	// then be shown to be unprotected.
	everything bool
	keys       map[[2]string]bool
	sources    map[string]bool
	volumes    map[string]bool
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
	// Every ops- volume belongs to incus-ops, not only the management ones.
	if source.LocalFile != nil && (ManagementName(source.LocalFile.Volume) || p.volumes[source.LocalFile.Volume]) {
		return true
	}
	return p.sources[canonical] || p.keys[[2]string{canonical, key}]
}

// ProtectedCredentials compiles the protection model from the same rules
// admission enforces.
func (set Set) ProtectedCredentials() ProtectedCredentials {
	providers, protected, err := set.providerReferences()
	if err != nil {
		return ProtectedCredentials{everything: true}
	}
	result := ProtectedCredentials{keys: map[[2]string]bool{}, sources: map[string]bool{}, volumes: map[string]bool{}}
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
		canonical := source.Canonical()
		if entry.filename != "" {
			result.keys[[2]string{canonical, entry.filename}] = true
			continue
		}
		// A whole provider is protected only as a management credential
		// volume; no directory of that volume is available to a workload.
		result.sources[canonical] = true
		if source.LocalFile != nil {
			result.volumes[source.LocalFile.Volume] = true
		}
	}
	return result
}
