package reconcile

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strconv"

	"github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/util"

	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/policy"
)

const secretFilesDevice = "ops-secret-files"

// ErrSecretMountForbidden: a secret or certificate file target outside
// /dev/shm needs a tmpfs disk that the project restrictions refuse.
var ErrSecretMountForbidden = errors.New("project restrictions forbid the tmpfs disk of a secret file target outside /dev/shm")

// tmpfsDiskAllowed mirrors the Incus 7.7 project check for a disk without a
// pool: a restricted project admits it only with restricted.devices.disk=allow
// and no path allow-list, which a tmpfs: source never matches.
func tmpfsDiskAllowed(project map[string]string) bool {
	return !util.IsTrue(project["restricted"]) ||
		(project["restricted.devices.disk"] == "allow" && project["restricted.devices.disk.paths"] == "")
}

// tmpfsRoots are the secret mount roots that need a tmpfs disk device.
// Private subdirectories under the container's native /dev/shm tmpfs do not
// need a pool-less Incus tmpfs: disk device (which restricted Incus projects
// forbid). incus-ops-init verifies /dev/shm is tmpfs and creates the 0700
// workload-private root before materializing.
func tmpfsRoots(hasFiles bool, mountRoots []string) []string {
	if !hasFiles && len(mountRoots) == 0 {
		return nil
	}
	if len(mountRoots) == 0 {
		return []string{policy.SecretDirectory}
	}
	var roots []string
	for _, root := range mountRoots {
		if !policy.IsShmSecretRoot(root) {
			roots = append(roots, root)
		}
	}
	return roots
}

// checkSecretMounts refuses a binding whose new tmpfs disk the project would
// reject. It runs before the launch contract is replaced and before the
// instance is stopped for the launch change, so a running instance keeps its
// current run.
func (a *Applier) checkSecretMounts(ctx context.Context, live *api.Instance, hasFiles bool, mountRoots []string) error {
	added := false
	for _, root := range tmpfsRoots(hasFiles, mountRoots) {
		device := live.Devices[secretMountDeviceName(root)]
		if device["source"] != "tmpfs:" || device["path"] != root {
			added = true
		}
	}
	if !added {
		return nil
	}
	project, err := a.native.GetProject(ctx)
	if err != nil || project == nil {
		return errors.Join(ErrRead, err)
	}
	if !tmpfsDiskAllowed(project.Config) {
		return ErrSecretMountForbidden
	}
	return nil
}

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
	uid, gid, err := processIdentity(instance, desired)
	if err != nil {
		return nil, err
	}
	for _, rootDir := range tmpfsRoots(hasFiles, mountRoots) {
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
