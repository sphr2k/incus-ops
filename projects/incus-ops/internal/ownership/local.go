package ownership

import (
	"maps"
	"slices"

	"github.com/lxc/incus/v7/shared/api"
	"github.com/sphr2k/incus-ops/internal/manifest"
)

// PlanManagedInstance writes local configuration. The optional OCI defaults
// must come from the image backing this incarnation. With no image evidence,
// existing OCI process values are retained unless explicitly overridden.
func PlanManagedInstance(live api.Instance, desired manifest.InstanceFields, last []Field, imageDefaults ...api.ConfigMap) (api.InstancePut, []Field, bool, error) {
	if (desired.Type != "" && string(desired.Type) != live.Type) ||
		(desired.Architecture != nil && *desired.Architecture != live.Architecture) {
		return api.InstancePut{}, nil, false, ErrImmutableChange
	}
	payload := live.Writable()
	payload.Restore, payload.Stateful, payload.DiskOnly = "", false, false
	payload.Description = ""
	if desired.Description != nil {
		payload.Description = *desired.Description
	}
	payload.Profiles = InstanceProfiles(live, desired)

	var wantedConfig map[string]string
	if desired.Config != nil {
		wantedConfig = *desired.Config
	}
	defaults := api.ConfigMap(nil)
	if len(imageDefaults) > 0 {
		defaults = imageDefaults[0]
	}
	profilesChanged := !slices.Equal(live.Profiles, payload.Profiles)
	payload.Config, last = planLocalConfig(live.Config, wantedConfig, last, func(key string) bool {
		return !(OCIProcessKey(key) && isOCI(live) && (defaults == nil || defaults[key] == live.Config[key]))
	}, func(key, value string) bool {
		return !profilesChanged && (live.ExpandedConfig[key] == value || (live.ExpandedConfig[key] == "" && defaults[key] == value))
	})
	// Incus materializes process defaults on create and rebuild. Keep matching
	// defaults and restore the image value when a local override is removed.
	for key, value := range defaults {
		if _, exists := live.Config[key]; exists && wantedConfig[key] == "" && value != "" {
			payload.Config[key] = value
		}
	}

	payload.Devices = make(api.DevicesMap)
	var wantedDevices map[string]map[string]string
	if desired.Devices != nil {
		wantedDevices = *desired.Devices
	}
	for name, current := range live.Devices {
		field := Field{Device, name}
		if _, wanted := wantedDevices[name]; wanted {
			continue
		}
		if current["type"] == "disk" && current["path"] == "/" {
			// The root device anchors the existing disk. Keep its storage
			// identity and quota while releasing optional local settings.
			root := make(map[string]string, 6)
			for _, key := range []string{"type", "path", "pool", "source", "size", "size.state"} {
				if value, ok := current[key]; ok {
					root[key] = value
				}
			}
			payload.Devices[name] = root
		}
		if !maps.Equal(current, payload.Devices[name]) {
			last = retainField(last, field)
		}
	}
	for name, device := range wantedDevices {
		if _, local := live.Devices[name]; local || profilesChanged || !maps.Equal(live.ExpandedDevices[name], device) {
			payload.Devices[name] = maps.Clone(device)
			current := live.Devices[name]
			if current["type"] == "disk" && current["path"] == "/" && device["type"] == "disk" && device["path"] == "/" {
				for _, key := range []string{"size", "size.state"} {
					if value, present := current[key]; present && device[key] == "" {
						payload.Devices[name][key] = value
					}
				}
			}
			last = retainField(last, Field{Device, name})
		}
	}
	if desired.Description != nil || live.Description != payload.Description {
		last = retainField(last, Field{Kind: Description})
	}
	if desired.Profiles != nil || profilesChanged {
		last = retainField(last, Field{Kind: Profiles})
	}
	changed := !maps.Equal(live.Config, payload.Config) ||
		!maps.EqualFunc(live.Devices, payload.Devices, maps.Equal) ||
		live.Description != payload.Description || profilesChanged
	fields, err := CanonicalFields(manifest.Identity{Kind: manifest.InstanceKind}, last)
	return payload, fields, changed, err
}

// InstanceProfiles applies the default profile selection on update. An explicit
// empty list selects no profiles.
func InstanceProfiles(live api.Instance, desired manifest.InstanceFields) []string {
	if desired.Profiles != nil {
		return append([]string{}, (*desired.Profiles)...)
	}
	if live.Profiles != nil {
		return []string{"default"}
	}
	return slices.Clone(live.Profiles)
}

// PlanVolume owns the description and explicit storage settings. The manifest
// only supports growth and creation-time IDs. Omission never clears a config
// key, including native settings such as security.shifted.
func PlanVolume(live api.StorageVolume, desired manifest.StorageVolumeFields, last []Field) (api.StorageVolumePut, []Field, bool, error) {
	if live.Type != "custom" || (desired.ContentType != "" && desired.ContentType != live.ContentType) {
		return api.StorageVolumePut{}, nil, false, ErrImmutableChange
	}
	payload := live.Writable()
	payload.Restore = ""
	payload.Description = ""
	if desired.Description != nil {
		payload.Description = *desired.Description
	}
	var wanted map[string]string
	if desired.Config != nil {
		wanted = *desired.Config
	}
	payload.Config, last = planLocalConfig(live.Config, wanted, last,
		func(string) bool { return false }, func(string, string) bool { return false })
	if desired.Description != nil || live.Description != payload.Description {
		last = retainField(last, Field{Kind: Description})
	}
	changed := !maps.Equal(live.Config, payload.Config) || live.Description != payload.Description
	fields, err := CanonicalFields(manifest.Identity{Kind: manifest.StorageVolumeKind}, last)
	return payload, fields, changed, err
}

// VolumePersistentConfig identifies settings describing storage already created.
func VolumePersistentConfig(key string) bool {
	switch key {
	case "initial.uid", "initial.gid", "block.filesystem", "block.create_options",
		"block.type", "lvm.stripes", "lvm.stripes.size", "zfs.block_mode":
		return true
	}
	return false
}

// OCIProcessKey reports the local defaults populated by Incus 7.7 from the
// OCI image's process metadata.
func OCIProcessKey(key string) bool {
	switch key {
	case "oci.entrypoint", "oci.cwd", "oci.uid", "oci.gid":
		return true
	}
	return false
}

func isOCI(live api.Instance) bool {
	return live.Config["image.type"] == "oci" || live.ExpandedConfig["volatile.container.oci"] == "true" ||
		live.Config["volatile.container.oci"] == "true"
}

func planLocalConfig(live api.ConfigMap, wanted map[string]string, last []Field,
	remove func(string) bool, inherited func(string, string) bool,
) (api.ConfigMap, []Field) {
	config := make(api.ConfigMap)
	last = slices.Clone(last)
	for key, value := range live {
		if !configKey(key) || (wanted[key] == "" && !remove(key)) {
			config[key] = value
		} else if wanted[key] == "" {
			last = retainField(last, Field{Config, key})
		}
	}
	for key, value := range wanted {
		field := Field{Config, key}
		// Record invalid paths so canonical validation rejects them, including
		// empty values which Incus represents as absence.
		if !configKey(key) {
			last = retainField(last, field)
			continue
		}
		if value == "" {
			continue
		}
		if _, local := live[key]; local || !inherited(key, value) {
			config[key] = value
			last = retainField(last, field)
		}
	}
	return config, last
}

func retainField(fields []Field, field Field) []Field {
	if !slices.Contains(fields, field) {
		return append(fields, field)
	}
	return fields
}
