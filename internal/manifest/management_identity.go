package manifest

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

// ManagementIdentity binds the role definitions and credential declarations
// installed by bootstrap. Workload-only revisions can keep this identity.
func (set Set) ManagementIdentity() (string, error) {
	roles, err := set.managementInstances()
	if err != nil {
		return "", err
	}
	config := struct {
		Metadata  Metadata
		Spec      IncusOpsSpec
		Roles     map[string]InstanceSpec
		Images    map[string]ImageSpec
		Providers map[string]SecretProviderSpec
		Secrets   map[string]SecretSpec
		Networks  map[string]NetworkSpec `json:",omitempty"`
	}{
		Metadata: identityMetadata(set.IncusOps.Metadata), Spec: set.IncusOps.Spec,
		Roles: make(map[string]InstanceSpec), Images: make(map[string]ImageSpec),
		Providers: make(map[string]SecretProviderSpec), Secrets: make(map[string]SecretSpec),
		Networks: make(map[string]NetworkSpec),
	}
	for _, role := range []Instance{roles.Reconciler, roles.Broker} {
		config.Roles[role.Metadata.Name] = role.Spec
		if ref := role.Spec.NetworkRef; ref != nil {
			for _, network := range set.Networks {
				if network.Metadata.Name == ref.Name {
					config.Networks[ref.Name] = network.Spec
				}
			}
		}
		for _, image := range set.Images {
			if role.Spec.ImageRef != nil && image.Metadata.Name == role.Spec.ImageRef.Name &&
				image.Metadata.Project == config.Metadata.Project {
				config.Images[image.Metadata.Name] = image.Spec
			}
		}
	}
	includeSecret := func(ref SecretReference) {
		for _, secret := range set.Secrets {
			if secret.Metadata.Project == config.Metadata.Project && secret.Metadata.Name == ref.Name {
				config.Secrets[ref.Name] = secret.Spec
				for _, provider := range set.Providers {
					if provider.Metadata.Project == config.Metadata.Project && provider.Metadata.Name == secret.Spec.Provider {
						config.Providers[provider.Metadata.Name] = provider.Spec
					}
				}
			}
		}
	}
	for _, alias := range config.Spec.BrokerProviders {
		for _, provider := range set.Providers {
			if provider.Metadata.Project == config.Metadata.Project && provider.Metadata.Name == alias {
				config.Providers[alias] = provider.Spec
				if provider.Spec.Doppler != nil {
					includeSecret(provider.Spec.Doppler.TokenRef)
				}
			}
		}
	}
	includeSecret(config.Spec.Credentials.IncusClientCertificate)
	includeSecret(config.Spec.Credentials.IncusClientKey)
	if config.Spec.Credentials.GitToken != nil {
		includeSecret(*config.Spec.Credentials.GitToken)
	}
	data, err := json.Marshal(config)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}
