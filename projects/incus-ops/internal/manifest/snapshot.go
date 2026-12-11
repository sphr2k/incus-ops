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
	Resources        []json.RawMessage     `json:"resources"`
	Assets           map[string]AssetEntry `json:"assets,omitempty"`
	ForeignDocuments []ForeignDocument     `json:"foreignDocuments,omitempty"`
	// ManagementInput lets a later release reproduce identity scheme 2.
	// Snapshots of releases before scheme 2 omit it.
	ManagementInput *managementInput `json:"managementInput,omitempty"`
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
	if total == 0 || total > maxDocuments {
		return nil, errInvalidSnapshot
	}
	resources := make([]any, 0, total)
	if set.Project != nil {
		item := *set.Project
		item.Metadata = identityMetadata(item.Metadata)
		resources = append(resources, item)
	}
	if set.IncusOps != nil {
		item := *set.IncusOps
		item.Metadata = identityMetadata(item.Metadata)
		resources = append(resources, item)
	}
	if set.ManagementConfiguration != nil {
		item := *set.ManagementConfiguration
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
	for _, item := range set.Networks {
		item.Metadata = identityMetadata(item.Metadata)
		resources = append(resources, item)
	}
	for _, item := range set.Instances {
		item.Metadata = identityMetadata(item.Metadata)
		resources = append(resources, item)
	}
	for _, item := range set.StorageVolumes {
		item.Metadata = identityMetadata(item.Metadata)
		resources = append(resources, item)
	}
	for _, item := range set.StoragePools {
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
	if decodeStrict(data, &env) != nil || len(env.Resources) == 0 || len(env.Resources) > maxDocuments {
		return Set{}, errInvalidSnapshot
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
	source := Set{ForeignDocuments: env.ForeignDocuments, Assets: env.Assets, management: env.ManagementInput}
	set, err := decodeWithSource("", maxSnapshotBytes, decodeJournal, members, source, inputs...)
	if err != nil {
		return Set{}, errInvalidSnapshot
	}
	return set, nil
}

// SameSnapshot reports whether next encodes the same revision as stored.
// A snapshot written before identity scheme 2 has no authored management
// input; reactivating the same revision may add it.
func SameSnapshot(stored, next []byte) bool {
	if bytes.Equal(stored, next) {
		return true
	}
	var before, after snapshotEnvelope
	if decodeStrict(stored, &before) != nil || decodeStrict(next, &after) != nil ||
		before.ManagementInput != nil || after.ManagementInput == nil {
		return false
	}
	after.ManagementInput = nil
	data, err := json.Marshal(after)
	return err == nil && bytes.Equal(stored, data)
}
