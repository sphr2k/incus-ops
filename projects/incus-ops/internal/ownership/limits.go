package ownership

import (
	"maps"
	"slices"

	"github.com/lxc/incus/v7/shared/api"
)

// InstanceLimit reports the managed keys exposed in limit diffs and considered
// for hot updates.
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
