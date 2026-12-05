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
	secrets := make(map[MetadataKey]SecretSpec, len(set.Secrets))
	for _, item := range set.Secrets {
		key := MetadataKey{item.Metadata.Project, item.Metadata.Name}
		secrets[key] = item.Spec
		_, found := providers[MetadataKey{key.Project, item.Spec.Provider}]
		legacy := set.Project == nil && len(set.Providers) == 0 && item.Spec.Provider == policy.Doppler
		if !found && !legacy {
			return nil, nil, errors.New("Secret requires a declared same-project provider")
		}
	}

	protected := make(map[providerKey]bool)
	protect := func(project string, ref SecretReference) bool {
		secret := secrets[MetadataKey{project, ref.Name}]
		owner := MetadataKey{project, secret.Provider}
		output := secret.Keys[ref.Key]
		if secret.Type != "Workload" || output.Key == "" || providers[owner].Type != "localFile" {
			return false
		}
		// Protection follows the source filename, including other aliases
		// of the same bytes in this provider's directory.
		key := providerKey{owner, output.Key}
		if protected[key] {
			return false
		}
		protected[key] = true
		return true
	}
	for key, provider := range providers {
		if provider.Doppler != nil && !protect(key.Project, provider.Doppler.TokenRef) {
			return nil, nil, errors.New("the Doppler token must select a direct same-project localFile output")
		}
	}
	if set.IncusOps != nil {
		project := set.IncusOps.Metadata.Project
		credentials := set.IncusOps.Spec.Credentials
		if !protect(project, credentials.IncusClientCertificate) || !protect(project, credentials.IncusClientKey) ||
			(credentials.GitToken != nil && !protect(project, *credentials.GitToken)) {
			return nil, nil, errors.New("management credentials must select direct same-project localFile outputs")
		}
		managementVolumes := make(map[string]bool)
		refs := []SecretReference{credentials.IncusClientCertificate, credentials.IncusClientKey}
		if credentials.GitToken != nil {
			refs = append(refs, *credentials.GitToken)
		}
		for _, ref := range refs {
			secret := secrets[MetadataKey{project, ref.Name}]
			managementVolumes[providers[MetadataKey{project, secret.Provider}].LocalFile.Volume] = true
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
			if provider.Doppler != nil {
				secret := secrets[MetadataKey{project, provider.Doppler.TokenRef.Name}]
				file := providers[MetadataKey{project, secret.Provider}].LocalFile
				if managementVolumes[file.Volume] {
					return nil, nil, errors.New("a Doppler provider cannot access a management credential volume")
				}
			}
		}
	}
	// RegistryAuth has a different consumer but cannot reuse a protected
	// bootstrap/token file either.
	for key, secret := range secrets {
		if secret.Type != "RegistryAuth" {
			continue
		}
		for _, output := range secret.Keys {
			if outputUsesProtected(MetadataKey{key.Project, secret.Provider}, secret, output, protected) {
				return nil, nil, errors.New("registry credentials cannot reuse a protected management credential")
			}
		}
	}
	for key, secret := range secrets {
		if secret.Type != "RegistryAuth" {
			continue
		}
		owner := MetadataKey{key.Project, secret.Provider}
		provider := providers[owner]
		if provider.Type == "" {
			return nil, nil, errors.New("RegistryAuth requires a declared same-project provider")
		}
		for _, output := range secret.Keys {
			plan, err := compileProjection(key.Project, provider, secret, output, providers, secrets).Plan()
			if err != nil {
				return nil, nil, err
			}
			for alias, candidate := range providers {
				if alias != owner && !sameDopplerConfig(candidate, provider) {
					continue
				}
				for _, input := range plan.Keys {
					protected[providerKey{alias, input}] = true
				}
			}
		}
	}
	return providers, protected, nil
}

func sameDopplerConfig(left, right SecretProviderSpec) bool {
	return left.Doppler != nil && right.Doppler != nil &&
		left.Doppler.Project == right.Doppler.Project && left.Doppler.Config == right.Doppler.Config
}

func outputUsesProtected(provider MetadataKey, secret SecretSpec, output SecretOutput, protected map[providerKey]bool) bool {
	if protected[providerKey{provider: provider}] {
		return true
	}
	if output.Key != "" {
		return protected[providerKey{provider, output.Key}]
	}
	for _, extract := range secret.Extract {
		if protected[providerKey{provider, extract.Key}] {
			return true
		}
	}
	return false
}

func compileProjection(project string, provider SecretProviderSpec, secret SecretSpec, output SecretOutput,
	providers map[MetadataKey]SecretProviderSpec, secrets map[MetadataKey]SecretSpec,
) policy.Projection {
	projection := policy.Projection{Key: output.Key, Template: output.Template}
	if output.Template != "" {
		projection.Extract = make(map[string]string, len(secret.Extract))
		for alias, extract := range secret.Extract {
			projection.Extract[alias] = extract.Key
		}
	}
	if local := provider.LocalFile; local != nil {
		value := policy.LocalSource(*local)
		projection.Source.LocalFile = &value
	}
	if doppler := provider.Doppler; doppler != nil {
		token := secrets[MetadataKey{project, doppler.TokenRef.Name}]
		file := providers[MetadataKey{project, token.Provider}].LocalFile
		maxAge, _ := time.ParseDuration(provider.MaxAge)
		projection.Source.Doppler = &policy.DopplerSource{
			Project: doppler.Project, Config: doppler.Config, MaxAge: maxAge,
			Token: policy.LocalSource(*file), TokenKey: token.Keys[doppler.TokenRef.Key].Key,
		}
	}
	return projection
}
