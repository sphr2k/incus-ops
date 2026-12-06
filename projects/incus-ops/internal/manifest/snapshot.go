package manifest

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
)

// Normalizing defaults and escaping strings can expand the bounded KYAML input.
const maxSnapshotBytes = 8 * MaxInputBytes

var errInvalidSnapshot = errors.New("invalid normalized manifest snapshot")

// EncodeSnapshot serializes desired resources for the private operation journal.
// Only identity metadata participates in reconciliation.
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
	for _, item := range set.SecretBindings {
		item.Metadata = identityMetadata(item.Metadata)
		resources = append(resources, item)
	}
	for _, item := range set.Files {
		item.Metadata = identityMetadata(item.Metadata)
		resources = append(resources, item)
	}
	for _, item := range set.Secrets {
		item.Metadata = identityMetadata(item.Metadata)
		resources = append(resources, item)
	}
	for _, item := range set.StoragePools {
		item.Metadata = identityMetadata(item.Metadata)
		resources = append(resources, item)
	}
	data, err := json.Marshal(resources)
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
	var resources []json.RawMessage
	if len(data) > maxSnapshotBytes || decodeStrict(data, &resources) != nil ||
		len(resources) == 0 || len(resources) > maxDocuments {
		return Set{}, errInvalidSnapshot
	}
	resources, err := translateSnapshotImages(resources)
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
	return set, nil
}
