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
		Providers map[string]SecretProviderSpec
		Secrets   map[string]SecretSpec
		Networks  map[string]NetworkSpec `json:",omitempty"`
	}{
		Metadata: identityMetadata(set.IncusOps.Metadata), Spec: set.IncusOps.Spec,
		Roles:     make(map[string]InstanceSpec),
		Providers: make(map[string]SecretProviderSpec), Secrets: make(map[string]SecretSpec),
	}
	// The status reader is a workload-only attachment. It does not change
	// either bootstrap management role's configuration or credentials.
	config.Spec.StatusConsumer = nil
	config.Spec.Prune = nil
	config.Spec.ScrapeConsumers = nil
	for _, role := range []Instance{roles.Reconciler, roles.Broker} {
		config.Roles[role.Metadata.Name] = role.Spec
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
	if before.Source.OCI.Digest == after.Source.OCI.Digest {
		return ImageSpec{}, noUpgrade
	}

	withoutDigest := set
	withoutDigest.Instances = append([]Instance(nil), set.Instances...)
	for i := range withoutDigest.Instances {
		instance := &withoutDigest.Instances[i]
		name := instance.Metadata.Name
		if instance.Metadata.Project == set.IncusOps.Metadata.Project &&
			(name == set.IncusOps.Spec.ReconcilerRef.Name || name == set.IncusOps.Spec.BrokerRef.Name) {
			source := *instance.Spec.Source.OCI
			source.Digest = before.Source.OCI.Digest
			instance.Spec.Source = &ImageSourceSpec{OCI: &source}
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
	return after, nil
}

func (set Set) managementImage() (ImageSpec, error) {
	roles, err := set.managementInstances()
	if err != nil {
		return ImageSpec{}, err
	}
	reconciler, ok := roles.Reconciler.Spec.ImportImage()
	broker, brokerOK := roles.Broker.Spec.ImportImage()
	if ok && brokerOK && reconciler.Source.OCI != nil && broker.Source.OCI != nil &&
		reconciler.Source.OCI.PullSecretRef == nil && broker.Source.OCI.PullSecretRef == nil &&
		reconciler.Architecture == broker.Architecture && *reconciler.Source.OCI == *broker.Source.OCI &&
		reconciler.Source.OCI.Digest != "sha256:"+strings.Repeat("0", 64) {
		return reconciler, nil
	}
	return ImageSpec{}, errors.New("management roles must use the same published public OCI image")
}
