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

func launchDevices(volumes *LaunchVolumes, launch journal.Launch, instance *api.Instance, desired *map[string]string, hasFiles bool, mountRoots []string) (api.DevicesMap, error) {
	if err := volumes.refuseLegacy(launch); err != nil {
		return nil, err
	}
	devices := volumes.devices(launch)
	if !hasFiles && len(mountRoots) == 0 {
		return devices, nil
	}
	roots := mountRoots
	if len(roots) == 0 {
		roots = []string{policy.SecretDirectory}
	}
	uid, gid, err := processIdentity(instance, desired)
	if err != nil {
		return nil, err
	}
	for _, rootDir := range roots {
		if policy.IsShmSecretRoot(rootDir) {
			// Private subdirectories under the container's native /dev/shm tmpfs
			// do not need a pool-less Incus tmpfs: disk device (which restricted
			// Incus projects forbid). incus-ops-init verifies /dev/shm is tmpfs
			// and creates the 0700 workload-private root before materializing.
			continue
		}
		devices[secretMountDeviceName(rootDir)] = map[string]string{
			"type": "disk", "source": "tmpfs:", "path": rootDir, "size": "1MiB",
			"initial.uid": strconv.FormatUint(uint64(uid), 10), "initial.gid": strconv.FormatUint(uint64(gid), 10), "initial.mode": "0700",
		}
	}
	return devices, nil
}

// processIdentity prefers Git-declared oci.uid/oci.gid so secret tmpfs ownership
// matches the identity applied in the same BoundInstance update.
func processIdentity(instance *api.Instance, desired *map[string]string) (uid, gid uint32, err error) {
	uidText, gidText := instance.ExpandedConfig["oci.uid"], instance.ExpandedConfig["oci.gid"]
	if desired != nil {
		if value, ok := (*desired)["oci.uid"]; ok {
			uidText = value
		}
		if value, ok := (*desired)["oci.gid"]; ok {
			gidText = value
		}
	}
	parsedUID, uidErr := strconv.ParseUint(uidText, 10, 32)
	parsedGID, gidErr := strconv.ParseUint(gidText, 10, 32)
	if uidErr != nil || gidErr != nil {
		return 0, 0, ErrLaunchMount
	}
	return uint32(parsedUID), uint32(parsedGID), nil
}
