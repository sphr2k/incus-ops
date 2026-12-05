package reconcile

import (
	"strconv"

	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/policy"
)

const secretFilesDevice = "ops-secret-files"

func launchDevices(volumes *LaunchVolumes, launch journal.Launch, instance *api.Instance, files bool) (api.DevicesMap, error) {
	devices := volumes.devices(launch)
	if !files {
		return devices, nil
	}
	uid, err := strconv.ParseUint(instance.ExpandedConfig["oci.uid"], 10, 32)
	if err != nil {
		return nil, ErrLaunchMount
	}
	gid, err := strconv.ParseUint(instance.ExpandedConfig["oci.gid"], 10, 32)
	if err != nil {
		return nil, ErrLaunchMount
	}
	devices[secretFilesDevice] = map[string]string{
		"type": "disk", "source": "tmpfs:", "path": policy.SecretDirectory, "size": "1MiB",
		"initial.uid": strconv.FormatUint(uid, 10), "initial.gid": strconv.FormatUint(gid, 10), "initial.mode": "0700",
	}
	return devices, nil
}
