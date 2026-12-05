// Package ownership computes native changes from desired, last-applied, and
// freshly read Incus fields. Its plans do not perform API operations.
package ownership

import (
	"cmp"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/lxc/incus/v7/shared/api"
	"github.com/sphr2k/incus-ops/internal/manifest"
)

type FieldKind string

const (
	Config      FieldKind = "config"
	Device      FieldKind = "device"
	Description FieldKind = "description"
	Profiles    FieldKind = "profiles"
)

// Field is an ownership boundary. A device is owned as a whole; config keys
// are independent, and the ordered profiles list is one field.
type Field struct {
	Kind FieldKind
	Name string
}

type ConflictError struct{ Field Field }

func (e *ConflictError) Error() string { return "desired field conflicts with an unowned Incus field" }

var (
	ErrInvalidField    = errors.New("invalid or duplicate field ownership path")
	ErrImmutableChange = errors.New("desired change requires an explicit lifecycle operation")
)

func CanonicalFields(identity manifest.Identity, fields []Field) ([]Field, error) {
	out := slices.Clone(fields)
	slices.SortFunc(out, func(a, b Field) int {
		return cmp.Or(cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.Name, b.Name))
	})
	for i, field := range out {
		allowed := false
		switch field.Kind {
		case Config:
			allowed = configKey(field.Name)
		case Device:
			allowed = identity.Kind == manifest.InstanceKind && fieldName(field.Name)
		case Profiles:
			allowed = identity.Kind == manifest.InstanceKind && field.Name == ""
		case Description:
			allowed = field.Name == ""
		}
		if !allowed || (i > 0 && out[i-1] == field) {
			return nil, ErrInvalidField
		}
	}
	return out, nil
}

func fieldName(name string) bool {
	return name != "" && len(name) <= 255 && !strings.ContainsAny(name, "/\\\x00\r\n\t ")
}

func configKey(name string) bool {
	return fieldName(name) && !strings.HasPrefix(name, "volatile.") &&
		!strings.HasPrefix(name, "image.") && !strings.HasPrefix(name, "user.incus-ops.")
}

// PlanInstance produces a full native PUT without changing the live object.
// Image replacement, architecture changes and power are lifecycle operations.
func PlanInstance(live api.Instance, desired manifest.InstanceFields, last []Field) (api.InstancePut, []Field, bool, error) {
	if (desired.Type != "" && string(desired.Type) != live.Type) ||
		(desired.Architecture != nil && *desired.Architecture != live.Architecture) {
		return api.InstancePut{}, nil, false, ErrImmutableChange
	}
	merged := live.Writable()
	merged.Restore = ""
	merged.Stateful = false

	identity := manifest.Identity{Kind: manifest.InstanceKind}
	next := make([]Field, 0)
	fields, err := CanonicalFields(identity, last)
	if err != nil {
		return api.InstancePut{}, nil, false, err
	}
	owned := make(map[Field]bool, len(fields))
	for _, field := range fields {
		owned[field] = true
	}

	merged.Config, next, err = mergeMap(merged.Config, live.ExpandedConfig, desired.Config, Config, owned, next, func(a, b string) bool { return a == b })
	if err != nil {
		return api.InstancePut{}, nil, false, err
	}
	merged.Devices, next, err = mergeMap(merged.Devices, live.ExpandedDevices, desired.Devices, Device, owned, next, maps.Equal)
	if err != nil {
		return api.InstancePut{}, nil, false, err
	}
	for name, device := range merged.Devices {
		merged.Devices[name] = maps.Clone(device)
	}

	merged.Description, next, err = mergeScalar(merged.Description, "", desired.Description,
		Field{Kind: Description}, owned, next, func(a, b string) bool { return a == b })
	if err != nil {
		return api.InstancePut{}, nil, false, err
	}
	merged.Profiles, next, err = mergeScalar(merged.Profiles, []string{}, desired.Profiles,
		Field{Kind: Profiles}, owned, next, slices.Equal)
	if err != nil {
		return api.InstancePut{}, nil, false, err
	}
	merged.Profiles = slices.Clone(merged.Profiles)

	changed := !maps.Equal(live.Config, merged.Config) ||
		!maps.EqualFunc(live.Devices, merged.Devices, maps.Equal) ||
		live.Description != merged.Description || !slices.Equal(live.Profiles, merged.Profiles)
	next, err = CanonicalFields(identity, next)
	return merged, next, changed, err
}

// PlanVolume preserves foreign config and treats a content-type change as an
// incompatible lifecycle request. It never restores snapshots or volumes.
func PlanVolume(live api.StorageVolume, desired manifest.StorageVolumeFields, last []Field) (api.StorageVolumePut, []Field, bool, error) {
	if live.Type != "custom" || (desired.ContentType != "" && desired.ContentType != live.ContentType) {
		return api.StorageVolumePut{}, nil, false, ErrImmutableChange
	}
	merged := live.Writable()
	merged.Restore = ""
	identity := manifest.Identity{Kind: manifest.StorageVolumeKind}
	fields, err := CanonicalFields(identity, last)
	if err != nil {
		return api.StorageVolumePut{}, nil, false, err
	}
	owned := make(map[Field]bool, len(fields))
	for _, field := range fields {
		owned[field] = true
	}

	var next []Field
	merged.Config, next, err = mergeMap(merged.Config, nil, desired.Config, Config, owned, nil, func(a, b string) bool { return a == b })
	if err != nil {
		return api.StorageVolumePut{}, nil, false, err
	}
	merged.Description, next, err = mergeScalar(merged.Description, "", desired.Description,
		Field{Kind: Description}, owned, next, func(a, b string) bool { return a == b })
	if err != nil {
		return api.StorageVolumePut{}, nil, false, err
	}
	changed := !maps.Equal(live.Config, merged.Config) || live.Description != merged.Description
	next, err = CanonicalFields(identity, next)
	return merged, next, changed, err
}

func mergeMap[M ~map[string]V, V any](live, expanded M, desired *map[string]V, kind FieldKind,
	owned map[Field]bool, next []Field, equal func(V, V) bool,
) (M, []Field, error) {
	merged := maps.Clone(live)
	var wanted map[string]V
	if desired != nil {
		wanted = *desired
	}
	for field := range owned {
		if field.Kind == kind {
			if _, keep := wanted[field.Name]; !keep {
				delete(merged, field.Name)
			}
		}
	}
	for name, value := range wanted {
		if !fieldName(name) || (kind == Config && !configKey(name)) {
			return nil, nil, ErrInvalidField
		}
		field := Field{kind, name}
		if !owned[field] {
			current, exists := live[name]
			if !exists {
				current, exists = expanded[name]
			}
			if exists {
				if !equal(current, value) {
					return nil, nil, &ConflictError{Field: field}
				}
				// Matching foreign values remain foreign.
				continue
			}
		}
		if merged == nil {
			merged = make(M)
		}
		merged[name] = value
		next = append(next, field)
	}
	return merged, next, nil
}

func mergeScalar[T any](live, empty T, desired *T, field Field, owned map[Field]bool,
	next []Field, equal func(T, T) bool,
) (T, []Field, error) {
	if desired == nil {
		if owned[field] {
			return empty, next, nil
		}
		return live, next, nil
	}
	if !owned[field] {
		if equal(live, *desired) {
			return live, next, nil
		}
		if !equal(live, empty) {
			return live, nil, &ConflictError{Field: field}
		}
	}
	return *desired, append(next, field), nil
}
