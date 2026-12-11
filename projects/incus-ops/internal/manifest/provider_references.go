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
// {provider, key} referenced by the management input (ManagementConfiguration or
// the deprecated IncusOps.credentials and SecretProvider.doppler.tokenRef),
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

	managed := set.ManagementConfiguration != nil
	if managed && set.IncusOps == nil {
		return nil, nil, errors.New("a ManagementConfiguration requires an IncusOps resource")
	}
	// A ManagementConfiguration holds provider tokens on its own protected
	// volumes; the deprecated form selects them with a Doppler tokenRef.
	for key, provider := range providers {
		if provider.Doppler == nil || managed {
			continue
		}
		if provider.Doppler.TokenRef == nil || !protectLocal(key.Project, *provider.Doppler.TokenRef) {
			return nil, nil, errors.New("the Doppler tokenRef must select a direct same-project localFile key")
		}
	}

	if set.IncusOps != nil {
		project := set.IncusOps.Metadata.Project
		if _, err := set.ManagementCredentialFiles(); err != nil {
			return nil, nil, err
		}
		for _, alias := range set.IncusOps.Spec.BrokerProviders {
			if _, exists := providers[MetadataKey{project, alias}]; !exists {
				return nil, nil, errors.New("management broker provider must be declared in the same project")
			}
		}
		if !managed {
			if err := protectLegacyManagement(project, *set.IncusOps.Spec.Credentials, set.IncusOps.Spec.BrokerProviders,
				providers, protected, protectLocal); err != nil {
				return nil, nil, err
			}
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

// protectLegacyManagement keeps the protection rules of the deprecated
// IncusOps.spec.credentials form: its referenced keys are protected, and the
// volumes holding them are protected as a whole.
func protectLegacyManagement(project string, credentials ManagementCredentials, brokerProviders []string,
	providers map[MetadataKey]SecretProviderSpec, protected map[providerKey]bool,
	protectLocal func(string, DirectSecretRef) bool,
) error {
	if !protectLocal(project, credentials.IncusClientCertificate) || !protectLocal(project, credentials.IncusClientKey) ||
		(credentials.GitToken != nil && !protectLocal(project, *credentials.GitToken)) {
		return errManagementCredentials
	}
	managementVolumes := make(map[string]bool)
	refs := []DirectSecretRef{credentials.IncusClientCertificate, credentials.IncusClientKey}
	if credentials.GitToken != nil {
		refs = append(refs, *credentials.GitToken)
	}
	for _, ref := range refs {
		managementVolumes[providers[MetadataKey{project, ref.Provider}].LocalFile.Volume] = true
	}
	for _, alias := range brokerProviders {
		provider := providers[MetadataKey{project, alias}]
		if provider.LocalFile != nil && managementVolumes[provider.LocalFile.Volume] {
			return errors.New("a broker provider cannot access a reconciler credential volume")
		}
	}
	for key, provider := range providers {
		if key.Project != project {
			continue
		}
		if provider.LocalFile != nil && managementVolumes[provider.LocalFile.Volume] {
			protected[providerKey{provider: key}] = true
		}
		if provider.Doppler != nil {
			file := providers[MetadataKey{project, provider.Doppler.TokenRef.Provider}].LocalFile
			if managementVolumes[file.Volume] {
				return errors.New("a Doppler provider cannot access a management credential volume")
			}
		}
	}
	return nil
}

func sameDopplerConfig(left, right SecretProviderSpec) bool {
	return left.Doppler != nil && right.Doppler != nil &&
		left.Doppler.Project == right.Doppler.Project && left.Doppler.Config == right.Doppler.Config
}

func (set Set) compileDirectProjection(project string, ref DirectSecretRef, encoding string,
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
		token, ok := set.dopplerToken(owner, providers)
		if !ok {
			return policy.Projection{}, errors.New("the Doppler provider has no declared token")
		}
		maxAge, _ := time.ParseDuration(provider.MaxAge)
		projection.Source.Doppler = &policy.DopplerSource{
			Project: doppler.Project, Config: doppler.Config, MaxAge: maxAge,
			Token: policy.LocalSource(token.Source), TokenKey: token.Key,
		}
	}
	if _, err := projection.Plan(); err != nil {
		return policy.Projection{}, err
	}
	return projection, nil
}

// DopplerSources lists every declared Doppler provider with its token file.
func (set Set) DopplerSources() []policy.DopplerSource {
	providers := set.providerSpecs()
	var sources []policy.DopplerSource
	for _, provider := range set.Providers {
		doppler := provider.Spec.Doppler
		if doppler == nil {
			continue
		}
		token, ok := set.dopplerToken(MetadataKey{provider.Metadata.Project, provider.Metadata.Name}, providers)
		if !ok {
			continue
		}
		sources = append(sources, policy.DopplerSource{Project: doppler.Project, Config: doppler.Config,
			Token: policy.LocalSource(token.Source), TokenKey: token.Key})
	}
	return sources
}

func (set Set) providerSpecs() map[MetadataKey]SecretProviderSpec {
	providers := make(map[MetadataKey]SecretProviderSpec, len(set.Providers))
	for _, provider := range set.Providers {
		providers[MetadataKey{provider.Metadata.Project, provider.Metadata.Name}] = provider.Spec
	}
	return providers
}

// ProviderCredentialVolumes lists the volumes that hold the credentials of
// the management's declared providers: a localFile provider's own volume, or
// the volume of a Doppler provider's token. They are mounted in the
// reconciler, which alone resolves provider material.
func (set Set) ProviderCredentialVolumes() []string {
	if set.IncusOps == nil {
		return nil
	}
	providers := set.providerSpecs()
	volumes := map[string]bool{}
	for _, name := range set.IncusOps.Spec.BrokerProviders {
		key := MetadataKey{set.IncusOps.Metadata.Project, name}
		provider, ok := providers[key]
		switch {
		case !ok:
		case provider.LocalFile != nil:
			volumes[provider.LocalFile.Volume] = true
		case provider.Doppler != nil:
			if token, ok := set.dopplerToken(key, providers); ok {
				volumes[token.Source.Volume] = true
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
	if source.LocalFile != nil && p.volumes[source.LocalFile.Volume] {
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
	// Every volume of a ManagementConfiguration is a management credential
	// volume as a whole.
	if set.ManagementConfiguration != nil {
		files, err := set.ManagementCredentialFiles()
		if err != nil {
			return ProtectedCredentials{everything: true}
		}
		for _, volume := range files.Volumes {
			local := policy.LocalSource(volume)
			result.sources[policy.ProviderSource{LocalFile: &local}.Canonical()] = true
			result.volumes[volume.Volume] = true
		}
	}
	return result
}
