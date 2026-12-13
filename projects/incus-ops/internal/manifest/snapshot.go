package manifest

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
)

// Normalizing defaults, escaping strings, and persisting bounded gitPath assets
// can expand the KYAML input.
const maxSnapshotBytes = 8*MaxInputBytes + maxTreeBytes

var errInvalidSnapshot = errors.New("invalid normalized manifest snapshot")

type snapshotEnvelope struct {
	Inclusion        *Inclusion            `json:"inclusion,omitempty"`
	Resources        []json.RawMessage     `json:"resources"`
	Assets           map[string]AssetEntry `json:"assets,omitempty"`
	ForeignDocuments []ForeignDocument     `json:"foreignDocuments,omitempty"`
	// ManagementInput lets a later release reproduce identity scheme 2.
	// Snapshots of releases before scheme 2 omit it.
	ManagementInput *managementInput `json:"managementInput,omitempty"`
	ExplicitDeletes []Identity       `json:"explicitDeletes,omitempty"`
}

// EncodeSnapshot serializes desired resources and any bounded referenced
// gitPath assets for the private operation journal.
func EncodeSnapshot(set Set) (json.RawMessage, error) {
	return encodeSnapshot(set, nil)
}

// EncodeClusterSnapshot validates a snapshot against externally enrolled members.
func EncodeClusterSnapshot(set Set, members []string) (json.RawMessage, error) {
	if len(members) == 0 {
		return nil, errInvalidSnapshot
	}
	return encodeSnapshot(set, members)
}

func encodeSnapshot(set Set, members []string) (json.RawMessage, error) {
	total := set.Count()
	if total == 0 && !set.Inclusion.Partial() || total > maxDocuments {
		return nil, errInvalidSnapshot
	}
	resources := make([]any, 0, total)
	if set.IncusOps != nil {
		item := *set.IncusOps
		item.Metadata = identityMetadata(item.Metadata)
		resources = append(resources, item)
	}
	for _, item := range set.Providers {
		item.Metadata = identityMetadata(item.Metadata)
		resources = append(resources, item)
	}
	for _, item := range set.DNSProviders {
		item.Metadata = identityMetadata(item.Metadata)
		resources = append(resources, item)
	}
	for _, item := range set.Certificates {
		item.Metadata = identityMetadata(item.Metadata)
		resources = append(resources, item)
	}
	for _, item := range set.Configurations {
		item.Metadata = identityMetadata(item.Metadata)
		resources = append(resources, item)
	}
	for _, item := range set.ManifestMappings {
		item.Metadata = identityMetadata(item.Metadata)
		resources = append(resources, item)
	}
	for _, item := range set.Ingresses {
		item.Metadata.Annotations = nil
		resources = append(resources, item)
	}
	for _, item := range set.ScrapeTargets {
		item.Metadata = identityMetadata(item.Metadata)
		resources = append(resources, item)
	}
	var explicitDeletes []Identity
	for _, item := range set.Instances {
		if item.Spec.explicitDelete {
			explicitDeletes = append(explicitDeletes, Identity{Kind: InstanceKind, Project: item.Metadata.Project, Name: item.Metadata.Name})
		}
		item.Metadata = identityMetadata(item.Metadata)
		resources = append(resources, item)
	}
	for _, item := range set.StorageVolumes {
		if item.Spec.explicitDelete {
			explicitDeletes = append(explicitDeletes, Identity{Kind: StorageVolumeKind, Project: item.Metadata.Project, Name: item.Metadata.Name, Pool: item.Spec.Pool, Member: placementMember(item.Spec.Placement)})
		}
		item.Metadata = identityMetadata(item.Metadata)
		resources = append(resources, item)
	}
	rawResources := make([]json.RawMessage, 0, len(resources))
	for _, res := range resources {
		encoded, err := json.Marshal(res)
		if err != nil {
			return nil, errInvalidSnapshot
		}
		rawResources = append(rawResources, encoded)
	}
	env := snapshotEnvelope{
		Resources:        rawResources,
		Assets:           set.Assets,
		ForeignDocuments: set.ForeignDocuments,
		ManagementInput:  set.management,
		ExplicitDeletes:  explicitDeletes,
	}
	if set.Inclusion.Partial() {
		env.Inclusion = &set.Inclusion
	}
	data, err := json.Marshal(env)
	if err != nil || len(data) > maxSnapshotBytes {
		return nil, errInvalidSnapshot
	}
	if _, err := decodeSnapshot(data, members); err != nil {
		return nil, err
	}
	return data, nil
}

func identityMetadata(meta Metadata) Metadata {
	return Metadata{Name: meta.Name, Project: meta.Project}
}

// DecodeSnapshot checks the internal journal format using the same resource
// schema and cross-resource validation as incoming manifests.
func DecodeSnapshot(data []byte) (Set, error) {
	return decodeSnapshot(data, nil)
}

// DecodeClusterSnapshot checks placement against the current enrollment, not the snapshot itself.
func DecodeClusterSnapshot(data []byte, members []string) (Set, error) {
	if len(members) == 0 {
		return Set{}, errInvalidSnapshot
	}
	return decodeSnapshot(data, members)
}

func decodeSnapshot(data []byte, members []string) (Set, error) {
	if len(data) > maxSnapshotBytes {
		return Set{}, errInvalidSnapshot
	}
	var env snapshotEnvelope
	if decodeStrict(data, &env) != nil || len(env.Resources) == 0 && env.Inclusion == nil || len(env.Resources) > maxDocuments {
		return Set{}, errInvalidSnapshot
	}
	var inclusion Inclusion
	if env.Inclusion != nil {
		inclusion = *env.Inclusion
	}
	if len(env.Resources) == 0 && inclusion.Partial() && len(env.Assets) == 0 &&
		len(env.ForeignDocuments) == 0 && env.ManagementInput == nil && len(env.ExplicitDeletes) == 0 {
		return Set{Inclusion: inclusion}, nil
	}
	resources, err := translateSnapshotImages(env.Resources)
	if err != nil {
		return Set{}, err
	}
	inputs := make([]io.Reader, 0, len(resources))
	for _, item := range resources {
		inputs = append(inputs, bytes.NewReader(item))
	}
	if !env.ManagementInput.valid() {
		return Set{}, errInvalidSnapshot
	}
	source := Set{Inclusion: inclusion, ForeignDocuments: env.ForeignDocuments, Assets: env.Assets, management: env.ManagementInput}
	set, err := decodeWithSource("", maxSnapshotBytes, decodeJournal, members, source, inputs...)
	if err != nil {
		return Set{}, errInvalidSnapshot
	}
	for _, key := range env.ExplicitDeletes {
		var explicit *bool
		switch key.Kind {
		case InstanceKind:
			for i := range set.Instances {
				item := &set.Instances[i]
				if (Identity{Kind: InstanceKind, Project: item.Metadata.Project, Name: item.Metadata.Name}) == key &&
					item.APIVersion == LifecycleVersion && item.Spec.DeletionPolicy == "Delete" {
					explicit = &item.Spec.explicitDelete
					break
				}
			}
		case StorageVolumeKind:
			for i := range set.StorageVolumes {
				item := &set.StorageVolumes[i]
				if (Identity{Kind: StorageVolumeKind, Project: item.Metadata.Project, Name: item.Metadata.Name, Pool: item.Spec.Pool, Member: placementMember(item.Spec.Placement)}) == key &&
					item.APIVersion == LifecycleVersion && item.Spec.DeletionPolicy == "Delete" {
					explicit = &item.Spec.explicitDelete
					break
				}
			}
		}
		if explicit == nil || *explicit {
			return Set{}, errInvalidSnapshot
		}
		*explicit = true
	}
	return set, nil
}

// SameSnapshot reports whether next encodes the same revision as stored.
// A snapshot written before identity scheme 2 has no authored management
// input. Older snapshots also omit authored Delete opt-ins. Reactivating
// the same verified revision can supply either piece of evidence.
func SameSnapshot(stored, next []byte) bool {
	if bytes.Equal(stored, next) {
		return true
	}
	var before, after snapshotEnvelope
	if decodeStrict(stored, &before) != nil || decodeStrict(next, &after) != nil {
		return false
	}
	if before.ManagementInput == nil {
		after.ManagementInput = nil
	}
	if len(before.ExplicitDeletes) == 0 {
		after.ExplicitDeletes = nil
	}
	data, err := json.Marshal(after)
	return err == nil && bytes.Equal(stored, data)
}
