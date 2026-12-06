package manifest

import (
	"bytes"
	"cmp"
	"fmt"
	"io"
	"slices"
)

// The proposed API version can only be decoded by the read-only migration
// planner. Live revisions and journal snapshots reject it.
const lifecyclePreviewVersion = "incus-ops.io/v1alpha3"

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
	images []Object[ImageSpec]
	refs   map[int]NamedReference
}

func (sources lifecycleSources) normalize(set Set, project string) error {
	if set.Project != nil {
		project = set.Project.Metadata.Name
	}
	images := make(map[MetadataKey]ImageSpec, len(sources.images))
	for _, image := range sources.images {
		scope := defaultString(image.Metadata.Project, project)
		key := MetadataKey{scope, image.Metadata.Name}
		if !validName(scope) || (set.Project != nil && scope != project) || images[key].Architecture != "" {
			return fmt.Errorf("Image %s has invalid scope or duplicate identity", image.Metadata.Name)
		}
		images[key] = image.Spec
	}
	for i := range set.Instances {
		item := &set.Instances[i]
		if item.APIVersion != lifecyclePreviewVersion {
			continue
		}
		if ref, ok := sources.refs[i]; ok {
			image, present := images[MetadataKey{item.Metadata.Project, ref.Name}]
			if !present || !resolveImageSource(&item.Spec, image) {
				return fmt.Errorf("Instance %s has an unresolved or conflicting Image reference", item.Metadata.Name)
			}
		}
		config := set.IncusOps
		management := config != nil && config.Metadata.Project == item.Metadata.Project &&
			(config.Spec.ReconcilerRef.Name == item.Metadata.Name || config.Spec.BrokerRef.Name == item.Metadata.Name)
		if err := item.Spec.normalizeInstancePolicy(item.APIVersion); err != nil {
			return fmt.Errorf("Instance %s: %w", item.Metadata.Name, err)
		}
		if err := item.Spec.normalize(true, management); err != nil {
			return fmt.Errorf("Instance %s: %w", item.Metadata.Name, err)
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
	spec.DeletionPolicy = defaultString(spec.DeletionPolicy, deletion)
}

// PlanLifecycleMigration compares whole rendered revisions without contacting
// Incus or changing the accepted revision. Removed declarations are explicit.
func PlanLifecycleMigration(project string, previous, proposed [][]byte) (LifecycleMigration, error) {
	before, err := DecodeFiles(project, previous)
	if err != nil {
		return LifecycleMigration{}, fmt.Errorf("previous revision: %w", err)
	}
	inputs := make([]io.Reader, 0, len(proposed))
	for _, data := range proposed {
		inputs = append(inputs, bytes.NewReader(data))
	}
	after, err := decodeWithinLimit(project, MaxInputBytes, decodeLifecyclePreview, inputs...)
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
	plan := LifecycleMigration{PreviewOnly: true, Instances: make([]LifecycleChange, 0, len(changes))}
	if after.IncusOps != nil && after.IncusOps.APIVersion == lifecyclePreviewVersion {
		plan.ProposedPrune = after.IncusOps.Spec.Prune == nil || *after.IncusOps.Spec.Prune
	}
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
