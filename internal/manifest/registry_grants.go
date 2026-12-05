package manifest

import (
	"errors"

	"github.com/sphr2k/incus-ops/internal/policy"
)

// RegistryGrants compiles only the two outputs of a same-project RegistryAuth
// reference whose origin and repository match the current pinned Instance source.
func (set Set) RegistryGrants() ([]policy.RegistryGrant, error) {
	if err := set.validateSourceSecrets(); err != nil {
		return nil, err
	}
	providers, _, err := set.providerReferences()
	if err != nil {
		return nil, err
	}
	secrets := make(map[MetadataKey]SecretSpec, len(set.Secrets))
	for _, item := range set.Secrets {
		secrets[MetadataKey{item.Metadata.Project, item.Metadata.Name}] = item.Spec
	}
	var grants []policy.RegistryGrant
	for _, instance := range set.Instances {
		if instance.Spec.Source == nil {
			continue
		}
		source := instance.Spec.Source.OCI
		if source == nil || source.PullSecretRef == nil {
			continue
		}
		project := instance.Metadata.Project
		secret := secrets[MetadataKey{project, source.PullSecretRef.Name}]
		provider := providers[MetadataKey{project, secret.Provider}]
		if provider.Type == "" {
			return nil, errors.New("RegistryAuth requires a declared same-project provider")
		}
		grant := policy.RegistryGrant{
			Target: policy.RegistryTarget{Project: project, Image: instance.Metadata.Name, Secret: source.PullSecretRef.Name,
				Registry: source.Registry, Repository: source.Repository, Digest: source.Digest},
			Username: compileProjection(project, provider, secret, secret.Keys["username"], providers, secrets),
			Password: compileProjection(project, provider, secret, secret.Keys["password"], providers, secrets),
		}
		if err := grant.Validate(); err != nil {
			return nil, err
		}
		grants = append(grants, grant)
	}
	legacy := make([]policy.Binding, 0, len(set.SecretBindings))
	for _, binding := range set.SecretBindings {
		env := make(map[string]string, len(binding.Spec.Env))
		for _, ref := range binding.Spec.Env {
			env[ref.Name] = ref.Key
		}
		legacy = append(legacy, policy.Binding{Project: binding.Metadata.Project, Env: env})
	}
	return grants, policy.CheckRegistryIsolation(grants, legacy)
}
