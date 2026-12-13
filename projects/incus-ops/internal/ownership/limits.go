package ownership

import (
	"maps"
	"slices"

	"github.com/lxc/incus/v7/shared/api"
	"github.com/sphr2k/incus-ops/internal/manifest"
)

// InstanceLimit reports always-owned managed config keys. Incus-Ops owns these
// on its instances independently of whether Git declares a local override. An
// absent desired value removes the live override; profile and native defaults
// remain effective. OCI image-default keys stay on the declared-field path.
func InstanceLimit(key string) bool {
	return slices.Contains(instanceLimitKeys[:], key)
}

var instanceLimitKeys = [...]string{
	"limits.cpu",
	"limits.memory",
	"boot.autostart",
	"boot.autostart.priority",
	"boot.autostart.delay",
	"boot.autorestart",
	"security.protection.delete",
}

// LimitChange is a shared managed-field diff for runtime reconciliation and
// CLI/OpenTofu plan review. An empty After means the desired override is absent.
type LimitChange struct {
	Key    string `json:"field"`
	Before string `json:"before"`
	After  string `json:"after"`
}

// InstanceLimitChanges compares always-owned local overrides only. An absent
// override leaves the effective value to the profile or Incus itself.
func InstanceLimitChanges(live api.ConfigMap, desired *map[string]string) []LimitChange {
	var changes []LimitChange
	for _, key := range instanceLimitKeys {
		before := live[key]
		var after string
		if desired != nil {
			after = (*desired)[key]
		}
		if before != after {
			changes = append(changes, LimitChange{Key: key, Before: before, After: after})
		}
	}
	return changes
}

func ApplyInstanceLimitChanges(live api.ConfigMap, changes []LimitChange) api.ConfigMap {
	config := maps.Clone(live)
	if config == nil {
		config = make(api.ConfigMap)
	}
	for _, change := range changes {
		if change.After == "" {
			delete(config, change.Key)
		} else {
			config[change.Key] = change.After
		}
	}
	return config
}

// PlanManagedInstance requires an already owned instance. Adoption uses
// the declared-field planner and establishes ownership separately.
func PlanManagedInstance(live api.Instance, desired manifest.InstanceFields, last []Field) (api.InstancePut, []Field, bool, error) {
	scoped := desired
	if desired.Config != nil {
		config := maps.Clone(*desired.Config)
		for key := range config {
			if InstanceLimit(key) {
				delete(config, key)
			}
		}
		scoped.Config = &config
	}
	otherFields := slices.DeleteFunc(slices.Clone(last), func(field Field) bool {
		return field.Kind == Config && InstanceLimit(field.Name)
	})
	description := Field{Kind: Description}
	if !slices.Contains(otherFields, description) && (live.Description != "" || scoped.Description != nil) {
		otherFields = append(otherFields, description)
	}
	profiles := Field{Kind: Profiles}
	if !slices.Contains(otherFields, profiles) && scoped.Profiles != nil {
		otherFields = append(otherFields, profiles)
	}
	secureBoot := Field{Kind: Config, Name: "security.secureboot"}
	_, localSecureBoot := live.Config[secureBoot.Name]
	if live.Type == string(api.InstanceTypeVM) && !slices.Contains(otherFields, secureBoot) &&
		(localSecureBoot || (scoped.Config != nil && (*scoped.Config)[secureBoot.Name] != "")) {
		otherFields = append(otherFields, secureBoot)
	}
	payload, next, changed, err := PlanInstance(live, scoped, otherFields)
	if err != nil {
		return api.InstancePut{}, nil, false, err
	}
	// Keep removal evidence even when a field was discovered from a local
	// override rather than a previously applied declaration.
	for _, field := range []Field{description, secureBoot} {
		if slices.Contains(otherFields, field) && !slices.Contains(next, field) {
			next = append(next, field)
		}
	}
	limits := InstanceLimitChanges(live.Config, desired.Config)
	if len(limits) != 0 {
		payload.Config = ApplyInstanceLimitChanges(payload.Config, limits)
	}
	for _, key := range instanceLimitKeys {
		field := Field{Config, key}
		// Record a removal in the journal so interrupted writes can be
		// recovered by verifying the absence of the override.
		if live.Config[key] != "" || payload.Config[key] != "" || slices.Contains(last, field) {
			next = append(next, field)
		}
	}
	next, err = CanonicalFields(manifest.Identity{Kind: manifest.InstanceKind}, next)
	return payload, next, changed || len(limits) != 0, err
}
