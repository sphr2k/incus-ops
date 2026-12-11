package manifest

import (
	"github.com/sphr2k/incus-ops/internal/policy"
)

// RegistryGrants compiles only the username/password direct references of each
// pinned OCI Instance source that declares pullAuth.
func (set Set) RegistryGrants() ([]policy.RegistryGrant, error) {
	if err := set.validateSourceSecrets(); err != nil {
		return nil, err
	}
	providers, _, err := set.providerReferences()
	if err != nil {
		return nil, err
	}
	var grants []policy.RegistryGrant
	for _, instance := range set.Instances {
		if instance.Spec.Source == nil {
			continue
		}
		source := instance.Spec.Source.OCI
		if source == nil || source.PullAuth == nil {
			continue
		}
		project := instance.Metadata.Project
		userProj, err := set.compileDirectProjection(project, source.PullAuth.Username, "", providers)
		if err != nil {
			return nil, err
		}
		passProj, err := set.compileDirectProjection(project, source.PullAuth.Password, "", providers)
		if err != nil {
			return nil, err
		}
		grant := policy.RegistryGrant{
			Target: policy.RegistryTarget{
				Project:    project,
				Image:      instance.Metadata.Name,
				Secret:     source.PullAuth.Username.Provider,
				Registry:   source.Registry,
				Repository: source.Repository,
				Digest:     source.Digest,
			},
			Username: userProj,
			Password: passProj,
		}
		if err := grant.Validate(); err != nil {
			return nil, err
		}
		grants = append(grants, grant)
	}
	return grants, nil
}
