// Package ownership computes native changes from desired and observed Incus fields.
// Its plans do not perform API operations.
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
