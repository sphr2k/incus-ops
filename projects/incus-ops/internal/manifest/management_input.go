package manifest

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
)

// managementInput is the canonical input of management identity scheme 2. It
// holds the authored specs of the management resources, as normalized to
// KYAML but before any release applies defaults, plus the target image of
// each role. Snapshots carry it, so a later release reproduces the identity
// from the same bytes instead of from its own defaults.
type managementInput struct {
	Scheme    int                `json:"scheme"`
	IncusOps  authoredResource   `json:"incusOps"`
	Roles     []authoredResource `json:"roles"`
	Networks  []authoredResource `json:"networks,omitempty"`
	Providers []authoredResource `json:"providers,omitempty"`
	// Management is the authored ManagementConfiguration. Sets with the
	// deprecated credential form omit it and keep their identity.
	Management *authoredResource            `json:"management,omitempty"`
	Release    map[string]managementRelease `json:"release"`
}

type authoredResource struct {
	Name    string          `json:"name"`
	Project string          `json:"project,omitempty"`
	Spec    json.RawMessage `json:"spec"`
}

// managementRelease is the target image of one role. It binds the release
// even when an Instance references a separate Image document.
type managementRelease struct {
	Architecture string `json:"architecture"`
	Registry     string `json:"registry"`
	Repository   string `json:"repository"`
	Digest       string `json:"digest"`
}

type authoredKey struct {
	kind    Kind
	project string
	name    string
}

// workloadOnlyIncusOpsFields name IncusOps fields that attach workloads, and
// the control API trust that the reconciler applies from the accepted
// revision. They change neither management role, as in identity scheme 1.
var workloadOnlyIncusOpsFields = []string{"statusConsumerRef", "prune", "scrapeDiscoveryConsumerRefs", "controlAPI"}

// captureAuthored records the authored spec of a resource that can take part
// in the management identity. Specs come from canonical JSON with sorted keys.
func (sources *lifecycleSources) captureAuthored(kind Kind, meta Metadata, spec json.RawMessage) {
	switch kind {
	case IncusOpsKind, InstanceKind, NetworkKind, SecretProviderKind, ManagementConfigurationKind:
	default:
		return
	}
	if sources.authored == nil {
		sources.authored = make(map[authoredKey]json.RawMessage)
	}
	sources.authored[authoredKey{kind, meta.Project, meta.Name}] = slices.Clone(spec)
}

// buildManagementInput selects the authored specs that identity scheme 1
// would hash in decoded form. Sets without management roles have no input.
func (set Set) buildManagementInput(authored map[authoredKey]json.RawMessage) (*managementInput, error) {
	roles, err := set.managementInstances()
	if err != nil {
		return nil, err
	}
	lookup := func(kind Kind, meta Metadata) (authoredResource, error) {
		for _, project := range []string{meta.Project, ""} {
			if spec, ok := authored[authoredKey{kind, project, meta.Name}]; ok {
				return authoredResource{Name: meta.Name, Project: meta.Project, Spec: spec}, nil
			}
		}
		return authoredResource{}, errors.New("management resource has no authored input")
	}
	input := &managementInput{Scheme: ManagementIdentityScheme, Release: make(map[string]managementRelease)}
	if input.IncusOps, err = lookup(IncusOpsKind, set.IncusOps.Metadata); err != nil {
		return nil, err
	}
	if input.IncusOps.Spec, err = withoutFields(input.IncusOps.Spec, workloadOnlyIncusOpsFields); err != nil {
		return nil, err
	}
	for _, role := range []Instance{roles.Reconciler, roles.Broker} {
		resource, err := lookup(InstanceKind, role.Metadata)
		if err != nil {
			return nil, err
		}
		input.Roles = append(input.Roles, resource)
		image, ok := role.Spec.ImportImage()
		if !ok || image.Source.OCI == nil {
			return nil, errors.New("management role requires an OCI image")
		}
		input.Release[role.Metadata.Name] = managementRelease{Architecture: image.Architecture,
			Registry: image.Source.OCI.Registry, Repository: image.Source.OCI.Repository, Digest: image.Source.OCI.Digest}
	}
	for _, network := range set.managementNetworks(roles) {
		resource, err := lookup(NetworkKind, network.Metadata)
		if err != nil {
			return nil, err
		}
		input.Networks = append(input.Networks, resource)
	}
	slices.SortFunc(input.Networks, func(a, b authoredResource) int { return strings.Compare(a.Name, b.Name) })
	for _, provider := range set.managementProviders() {
		resource, err := lookup(SecretProviderKind, provider.Metadata)
		if err != nil {
			return nil, err
		}
		input.Providers = append(input.Providers, resource)
	}
	if config := set.ManagementConfiguration; config != nil {
		resource, err := lookup(ManagementConfigurationKind, config.Metadata)
		if err != nil {
			return nil, err
		}
		input.Management = &resource
	}
	return input, nil
}

func withoutFields(spec json.RawMessage, fields []string) (json.RawMessage, error) {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(spec, &object); err != nil {
		return nil, err
	}
	for _, field := range fields {
		delete(object, field)
	}
	return json.Marshal(object)
}

// valid checks a management input read from a snapshot. Its content is
// bound by the identity hash; this check only bounds its shape.
func (input *managementInput) valid() bool {
	if input == nil {
		return true
	}
	if input.Scheme != ManagementIdentityScheme || len(input.Roles) != 2 || len(input.Release) != 2 ||
		len(input.Networks) > maxDocuments || len(input.Providers) > maxDocuments || !input.IncusOps.valid() ||
		(input.Management != nil && !input.Management.valid()) {
		return false
	}
	for _, list := range [][]authoredResource{input.Roles, input.Networks, input.Providers} {
		for _, resource := range list {
			if !resource.valid() {
				return false
			}
		}
	}
	for _, role := range input.Roles {
		release, ok := input.Release[role.Name]
		if !ok || release.Digest == "" || release.Architecture == "" {
			return false
		}
	}
	return true
}

func (resource authoredResource) valid() bool {
	return validName(resource.Name) && (resource.Project == "" || validName(resource.Project)) &&
		len(resource.Spec) > 1 && resource.Spec[0] == '{' && json.Valid(resource.Spec)
}
