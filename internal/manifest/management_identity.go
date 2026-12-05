package manifest

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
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
	}
	for _, role := range []Instance{roles.Reconciler, roles.Broker} {
		config.Roles[role.Metadata.Name] = role.Spec
		for _, image := range set.Images {
			if role.Spec.ImageRef != nil && image.Metadata.Name == role.Spec.ImageRef.Name &&
				image.Metadata.Project == config.Metadata.Project {
				config.Images[image.Metadata.Name] = image.Spec
			}
		}
	}
	for _, network := range set.managementNetworks(roles) {
		if config.Networks == nil {
			config.Networks = make(map[string]NetworkSpec)
		}
		config.Networks[network.Metadata.Name] = network.Spec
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

// ManagementUpgrade recognizes a change to the single public OCI image shared
// by both management roles. All other bootstrap inputs must remain equivalent.
func (set Set) ManagementUpgrade(previous Set) (ImageSpec, error) {
	before, err := previous.managementImage()
	if err != nil {
		return ImageSpec{}, err
	}
	after, err := set.managementImage()
	if err != nil {
		return ImageSpec{}, err
	}
	noUpgrade := errors.New("management upgrade requires a digest change on the shared image")
	if before.Metadata.Name != after.Metadata.Name || before.Metadata.Project != after.Metadata.Project || before.Spec.Source.OCI.Digest == after.Spec.Source.OCI.Digest {
		return ImageSpec{}, noUpgrade
	}

	// Copy the slice and OCI source before substituting the old digest.
	withoutDigest := set
	withoutDigest.Images = append([]Image(nil), set.Images...)
	for i := range withoutDigest.Images {
		image := &withoutDigest.Images[i]
		if image.Metadata.Name == after.Metadata.Name && image.Metadata.Project == after.Metadata.Project {
			source := *image.Spec.Source.OCI
			source.Digest = before.Spec.Source.OCI.Digest
			image.Spec.Source.OCI = &source
		}
	}
	oldIdentity, err := previous.ManagementIdentity()
	if err != nil {
		return ImageSpec{}, err
	}
	sameIdentity, err := withoutDigest.ManagementIdentity()
	if err != nil || sameIdentity != oldIdentity {
		return ImageSpec{}, noUpgrade
	}
	return after.Spec, nil
}

func (set Set) managementImage() (Image, error) {
	roles, err := set.managementInstances()
	if err != nil {
		return Image{}, err
	}
	if roles.Reconciler.Spec.ImageRef != nil && roles.Broker.Spec.ImageRef != nil &&
		*roles.Reconciler.Spec.ImageRef == *roles.Broker.Spec.ImageRef {
		for _, image := range set.Images {
			if image.Metadata.Name == roles.Reconciler.Spec.ImageRef.Name &&
				image.Metadata.Project == roles.Reconciler.Metadata.Project && image.Spec.Source.OCI != nil &&
				image.Spec.Source.OCI.PullSecretRef == nil &&
				image.Spec.Source.OCI.Digest != "sha256:"+strings.Repeat("0", 64) {
				image.Metadata = identityMetadata(image.Metadata)
				return image, nil
			}
		}
	}
	return Image{}, errors.New("management roles must share a published public OCI image")
}
