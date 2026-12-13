package manifest

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
)

// LifecycleVersion opts a resource into the versioned lifecycle contract.
const LifecycleVersion = "incus-ops.io/v1alpha3"

type Lifecycle struct {
	PowerState     string `json:"powerState"`
	RootLifecycle  string `json:"rootLifecycle"`
	UpdatePolicy   string `json:"updatePolicy"`
	DeletionPolicy string `json:"deletionPolicy"`
}

type LifecycleChange struct {
	Project         string     `json:"project"`
	Name            string     `json:"name"`
	PreviousVersion string     `json:"previousVersion,omitempty"`
	ProposedVersion string     `json:"proposedVersion,omitempty"`
	Previous        *Lifecycle `json:"previous"`
	Proposed        *Lifecycle `json:"proposed"`
}

type LifecycleMigration struct {
	PreviewOnly   bool              `json:"previewOnly"`
	PreviousPrune bool              `json:"previousPrune"`
	ProposedPrune bool              `json:"proposedPrune"`
	Instances     []LifecycleChange `json:"instances"`
}

type lifecycleSources struct {
	images   []Object[ImageSpec]
	refs     map[int]NamedReference
	authored map[authoredKey]json.RawMessage
}

func (sources lifecycleSources) normalize(set Set, project string) error {
	if len(sources.images) > 0 && len(sources.refs) == 0 {
		return invalidDeclaration("Image", Metadata{Project: defaultString(sources.images[0].Metadata.Project, project), Name: sources.images[0].Metadata.Name},
			errors.New("image declarations require a v1alpha3 instance imageRef"))
	}
	images := make(map[MetadataKey]ImageSpec, len(sources.images))
	for _, image := range sources.images {
		scope := defaultString(image.Metadata.Project, project)
		key := MetadataKey{scope, image.Metadata.Name}
		if !validName(scope) || images[key].Architecture != "" {
			return fmt.Errorf("image %s has invalid scope or duplicate identity", image.Metadata.Name)
		}
		images[key] = image.Spec
	}
	for i := range set.Instances {
		item := &set.Instances[i]
		if item.APIVersion != LifecycleVersion {
			continue
		}
		if ref, ok := sources.refs[i]; ok {
			image, present := images[MetadataKey{item.Metadata.Project, ref.Name}]
			if !present || !resolveImageSource(&item.Spec, image) {
				return invalidDeclaration(InstanceKind, item.Metadata, fmt.Errorf("Instance %s has an unresolved or conflicting Image reference", item.Metadata.Name))
			}
		}
		config := set.IncusOps
		management := config != nil && config.Metadata.Project == item.Metadata.Project &&
			(config.Spec.ReconcilerRef.Name == item.Metadata.Name || config.Spec.BrokerRef.Name == item.Metadata.Name)
		if !management || item.Spec.Health != nil || item.Spec.RestartOnCrash != nil {
			if err := item.Spec.normalizeInstancePolicy(item.APIVersion); err != nil {
				return invalidDeclaration(InstanceKind, item.Metadata, fmt.Errorf("Instance %s: %w", item.Metadata.Name, err))
			}
		}
		if err := item.Spec.normalize(true, management); err != nil {
			return invalidDeclaration(InstanceKind, item.Metadata, fmt.Errorf("Instance %s: %w", item.Metadata.Name, err))
		}
	}
	return nil
}

func (spec *InstanceSpec) applyLifecycleDefaults(preview, management, oci bool) {
	power, root := "Unmanaged", "Persistent"
	if preview && oci && !management {
		power, root = "Running", "Disposable"
	}
	spec.PowerState = defaultString(spec.PowerState, power)
	spec.RootLifecycle = defaultString(spec.RootLifecycle, root)
	update, deletion := "Manual", "Retain"
	if preview && spec.RootLifecycle == "Disposable" {
		deletion = "Delete"
		if spec.AllowRestart == nil || *spec.AllowRestart {
			update = "RecreateRoot"
		}
	}
	spec.UpdatePolicy = defaultString(spec.UpdatePolicy, update)
	if preview && spec.UpdatePolicy == "RecreateRoot" && spec.AllowRestart == nil {
		allow := true
		spec.AllowRestart = &allow
	}
	spec.DeletionPolicy = defaultString(spec.DeletionPolicy, deletion)
}

// PlanLifecycleMigration compares whole rendered revisions without contacting
// Incus or changing the accepted revision. Removed declarations are explicit.
func PlanLifecycleMigration(project string, previous, proposed [][]byte) (LifecycleMigration, error) {
	before, err := DecodeFiles(project, previous)
	if err != nil {
		return LifecycleMigration{}, fmt.Errorf("previous revision: %w", err)
	}
	after, err := DecodeFiles(project, proposed)
	if err != nil {
		return LifecycleMigration{}, fmt.Errorf("proposed revision: %w", err)
	}

	changes := make(map[MetadataKey]LifecycleChange)
	for _, item := range before.Instances {
		key := MetadataKey{item.Metadata.Project, item.Metadata.Name}
		changes[key] = LifecycleChange{Project: key.Project, Name: key.Name,
			PreviousVersion: item.APIVersion, Previous: lifecycleOf(item.Spec)}
	}
	for _, item := range after.Instances {
		key := MetadataKey{item.Metadata.Project, item.Metadata.Name}
		change := changes[key]
		change.Project, change.Name = key.Project, key.Name
		change.ProposedVersion, change.Proposed = item.APIVersion, lifecycleOf(item.Spec)
		changes[key] = change
	}
	plan := LifecycleMigration{PreviewOnly: true, PreviousPrune: before.PruneEnabled(),
		ProposedPrune: after.PruneEnabled(), Instances: make([]LifecycleChange, 0, len(changes))}
	for _, change := range changes {
		plan.Instances = append(plan.Instances, change)
	}
	slices.SortFunc(plan.Instances, func(a, b LifecycleChange) int {
		return cmp.Or(cmp.Compare(a.Project, b.Project), cmp.Compare(a.Name, b.Name))
	})
	return plan, nil
}

func lifecycleOf(spec InstanceSpec) *Lifecycle {
	return &Lifecycle{spec.PowerState, spec.RootLifecycle, spec.UpdatePolicy, spec.DeletionPolicy}
}

// ExplicitlyDeletes identifies an authored opt-in for an existing resource.
func (spec InstanceSpec) ExplicitlyDeletes() bool { return spec.explicitDelete }

func (spec StorageVolumeSpec) ExplicitlyDeletes() bool { return spec.explicitDelete }

func (set Set) PruneEnabled() bool {
	if set.IncusOps == nil || set.IncusOps.APIVersion != LifecycleVersion {
		return false
	}
	if setting := set.IncusOps.Spec.Prune; setting != nil {
		return *setting
	}
	return set.Cluster() == nil
}
