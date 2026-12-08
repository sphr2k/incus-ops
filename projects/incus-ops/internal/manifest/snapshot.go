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
	Resources []json.RawMessage     `json:"resources"`
	Assets    map[string]AssetEntry `json:"assets,omitempty"`
}

// EncodeSnapshot serializes desired resources and any bounded referenced
// gitPath assets for the private operation journal.
func EncodeSnapshot(set Set) (json.RawMessage, error) {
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
		Resources: rawResources,
		Assets:    set.Assets,
	}
	data, err := json.Marshal(env)
	if err != nil || len(data) > maxSnapshotBytes {
		return nil, errInvalidSnapshot
	}
	if _, err := DecodeSnapshot(data); err != nil {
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
	set, err := decodeWithinLimit("", maxSnapshotBytes, decodeJournal, inputs...)
	if err != nil {
		return Set{}, errInvalidSnapshot
	}
	if len(env.Assets) > 0 {
		set.Assets = env.Assets
		if _, err := set.CompileInstanceConfigurations(); err != nil {
			return Set{}, errInvalidSnapshot
		}
	}
	return set, nil
}
