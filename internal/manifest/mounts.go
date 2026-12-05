package manifest

import (
	"errors"
	"maps"
	"path"
	"strings"
)

// normalizeMounts lowers the shorthand to native devices before graph,
// snapshot, ownership and apply processing.
func (spec *InstanceSpec) normalizeMounts() error {
	if spec.StoragePool == "" && len(spec.Mounts) == 0 {
		return nil
	}
	if spec.StoragePool != "" && !validName(spec.StoragePool) {
		return errors.New("instance storagePool must be a valid pool name")
	}

	devices := make(map[string]map[string]string)
	targets := make(map[string]bool)
	if spec.Incus.Devices != nil {
		maps.Copy(devices, *spec.Incus.Devices)
		for _, device := range devices {
			target := path.Clean(device["path"])
			if target == "/" && spec.StoragePool != "" && device["pool"] != spec.StoragePool {
				return errors.New("native root disk conflicts with storagePool")
			}
			targets[target] = true
		}
	}
	if spec.StoragePool != "" && !targets["/"] {
		if _, exists := devices["root"]; exists {
			return errors.New("generated root disk conflicts with a native device")
		}
		devices["root"] = map[string]string{"type": "disk", "pool": spec.StoragePool, "path": "/"}
	}
	for name, mount := range spec.Mounts {
		if !validName(name) || ManagementName(name) || !validName(mount.Volume) || ManagementName(mount.Volume) {
			return errors.New("mount requires a valid device and custom volume name")
		}
		if !absoluteFilePath(mount.Path) {
			return errors.New("mount requires a clean absolute path outside the root")
		}
		_, exists := devices[name]
		if exists || targets[mount.Path] {
			return errors.New("mount conflicts with another device or target")
		}
		pool := defaultString(mount.Pool, spec.StoragePool)
		if !validName(pool) {
			return errors.New("mount requires a valid pool")
		}
		device := map[string]string{"type": "disk", "pool": pool, "source": mount.Volume, "path": mount.Path}
		if mount.ReadOnly {
			device["readonly"] = "true"
		}
		devices[name] = device
		targets[mount.Path] = true
	}

	spec.Incus.Devices = &devices
	spec.StoragePool = ""
	spec.Mounts = nil
	return nil
}

func absoluteFilePath(target string) bool {
	return strings.HasPrefix(target, "/") && path.Clean(target) == target && target != "/" &&
		!strings.ContainsAny(target, "\\\x00\r\n")
}
