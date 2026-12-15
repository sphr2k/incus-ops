package manifest

import (
	"maps"
	"slices"
)

// ReferencedPools names every native storage pool the deployment's
// instances and volumes use. Pools belong to OpenTofu; this is what
// incus-ops verifies.
func (set Set) ReferencedPools() []string {
	pools := make(map[string]bool)
	for _, instance := range set.Instances {
		if instance.Spec.Incus.Devices != nil {
			for _, device := range *instance.Spec.Incus.Devices {
				if device["type"] == "disk" && device["pool"] != "" {
					pools[device["pool"]] = true
				}
			}
		}
	}
	for _, volume := range set.StorageVolumes {
		if volume.Spec.Pool != "" {
			pools[volume.Spec.Pool] = true
		}
	}
	return slices.Sorted(maps.Keys(pools))
}
