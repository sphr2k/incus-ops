package ownership

import (
	"encoding/json"
	"slices"

	"github.com/lxc/incus/v7/shared/api"
	"github.com/sphr2k/incus-ops/internal/manifest"
)

// ProjectionFields includes relinquished fields so verification can confirm
// they were removed, as well as fields retained or claimed by the operation.
func ProjectionFields(before, after []Field) []Field {
	out := slices.Clone(before)
	for _, field := range after {
		if !slices.Contains(out, field) {
			out = append(out, field)
		}
	}
	return out
}

// InstanceProjection canonically represents just the selected local fields.
// The caller hashes these bytes and discards the original values.
func InstanceProjection(native api.InstancePut, fields []Field) ([]byte, error) {
	return projection(manifest.InstanceKind, native.Config, native.Devices, native.Description, native.Profiles, fields)
}

func VolumeProjection(native api.StorageVolumePut, fields []Field) ([]byte, error) {
	return projection(manifest.StorageVolumeKind, native.Config, nil, native.Description, nil, fields)
}

func projection(kind manifest.Kind, config api.ConfigMap, devices api.DevicesMap, description string, profiles []string, fields []Field) ([]byte, error) {
	fields, err := CanonicalFields(manifest.Identity{Kind: kind}, fields)
	if err != nil {
		return nil, err
	}
	type value struct {
		Field
		Present bool
		Value   any
	}
	out := make([]value, 0, len(fields))
	for _, field := range fields {
		entry := value{Field: field}
		switch field.Kind {
		case Config:
			val, ok := config[field.Name]
			entry.Present, entry.Value = ok, val
		case Device:
			val, ok := devices[field.Name]
			entry.Present, entry.Value = ok, val
		case Description:
			entry.Present, entry.Value = true, description
		case Profiles:
			if profiles == nil {
				profiles = []string{}
			}
			entry.Present, entry.Value = true, profiles
		}
		out = append(out, entry)
	}
	return json.Marshal(out)
}
