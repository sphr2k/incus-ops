package reconcile

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"

	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/policy"
)

const secretFilesDevice = "ops-secret-files"

func secretMountDeviceName(mountRoot string) string {
	if mountRoot == policy.SecretDirectory {
		return secretFilesDevice
	}
	sum := sha256.Sum256([]byte(mountRoot))
	return "ops-secret-" + hex.EncodeToString(sum[:6])
}

func launchDevices(volumes *LaunchVolumes, launch journal.Launch, instance *api.Instance, hasFiles bool, mountRoots []string) (api.DevicesMap, error) {
	devices := volumes.devices(launch)
	if !hasFiles && len(mountRoots) == 0 {
		return devices, nil
	}
	roots := mountRoots
	if len(roots) == 0 {
		roots = []string{policy.SecretDirectory}
	}
	uid, err := strconv.ParseUint(instance.ExpandedConfig["oci.uid"], 10, 32)
	if err != nil {
		return nil, ErrLaunchMount
	}
	gid, err := strconv.ParseUint(instance.ExpandedConfig["oci.gid"], 10, 32)
	if err != nil {
		return nil, ErrLaunchMount
	}
	for _, rootDir := range roots {
		devices[secretMountDeviceName(rootDir)] = map[string]string{
			"type": "disk", "source": "tmpfs:", "path": rootDir, "size": "1MiB",
			"initial.uid": strconv.FormatUint(uid, 10), "initial.gid": strconv.FormatUint(gid, 10), "initial.mode": "0700",
		}
	}
	return devices, nil
}
