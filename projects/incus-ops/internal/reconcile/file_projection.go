package reconcile

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/ownership"
)

const projectedFilePrefix = "ops-file-"

var (
	ErrFileUpdatePending = errors.New("configuration file update needs an authorized restart")
	ErrFileMountConflict = errors.New("configuration file target conflicts with an existing mount")
	// ErrLiveFileUpdate reports a changed static file declared Live on a
	// running instance. Static files are mounted read-only and cannot be
	// replaced without a restart, which Live does not authorize.
	ErrLiveFileUpdate = errors.New("static configuration file declared Live cannot be updated without a restart")
)

func fileDevices(devices map[string]map[string]string) map[string]map[string]string {
	out := make(map[string]map[string]string)
	for name, device := range devices {
		if strings.HasPrefix(name, projectedFilePrefix) || name == manifest.DeploymentStatusDevice {
			out[name] = device
		}
	}
	return out
}

func (a *Applier) checkFileTargets(ctx context.Context, live *api.Instance, desired manifest.InstanceFields, owned []ownership.Field) error {
	if desired.Devices == nil {
		return nil
	}
	projected := fileDevices(*desired.Devices)
	if len(projected) == 0 {
		return nil
	}
	check := func(devices map[string]map[string]string, inherited bool) error {
		for name, device := range devices {
			target := device["path"]
			if target == "" || target == "/" {
				continue
			}
			for projectedName, projection := range projected {
				destination := projection["path"]
				if target != destination && !strings.HasPrefix(target, destination+"/") && !strings.HasPrefix(destination, target+"/") {
					continue
				}
				if !inherited && projectedName == name && slices.Contains(owned, ownership.Field{Kind: ownership.Device, Name: name}) {
					continue
				}
				return ErrFileMountConflict
			}
		}
		return nil
	}
	if live != nil {
		if err := check(live.ExpandedDevices, false); err != nil {
			return err
		}
	}
	profiles := []string{"default"}
	if desired.Profiles != nil {
		profiles = *desired.Profiles
	} else if live != nil {
		profiles = ownership.InstanceProfiles(*live, desired)
	}
	for _, name := range profiles {
		profile, _, err := a.native.GetProfile(ctx, name)
		if err != nil || profile == nil {
			return ErrFileMountConflict
		}
		if err := check(profile.Devices, true); err != nil {
			return err
		}
	}
	return nil
}

func fileDevicesChanged(live *api.Instance, desired manifest.InstanceFields, owned []ownership.Field) bool {
	before := fileDevices(live.Devices)
	for name := range before {
		if !slices.Contains(owned, ownership.Field{Kind: ownership.Device, Name: name}) {
			delete(before, name)
		}
	}
	if desired.Devices == nil {
		return len(before) != 0
	}
	return !maps.EqualFunc(before, fileDevices(*desired.Devices), maps.Equal)
}

// WithLiveFiles returns an applier that treats the named projected file
// devices as declared Live for this instance.
func (a *Applier) WithLiveFiles(devices []string) *Applier {
	scoped := *a
	scoped.liveFiles = devices
	return &scoped
}

// liveFileUpdatePending reports whether a file device declared Live differs
// from the one the running instance has, or is not mounted yet.
func liveFileUpdatePending(live *api.Instance, desired manifest.InstanceFields, liveFiles []string) bool {
	if desired.Devices == nil {
		return false
	}
	for _, name := range liveFiles {
		if want, declared := (*desired.Devices)[name]; declared && !maps.Equal(want, live.Devices[name]) {
			return true
		}
	}
	return false
}

// restartFilesChanged reports whether file devices other than the declared
// Live ones changed. A file that is no longer declared has no activation any
// more and counts here.
func restartFilesChanged(live *api.Instance, desired manifest.InstanceFields, owned []ownership.Field, liveFiles []string) bool {
	before := fileDevices(live.Devices)
	for name := range before {
		if !slices.Contains(owned, ownership.Field{Kind: ownership.Device, Name: name}) {
			delete(before, name)
		}
	}
	after := map[string]map[string]string{}
	if desired.Devices != nil {
		after = fileDevices(*desired.Devices)
	}
	for _, name := range liveFiles {
		if _, declared := after[name]; declared {
			delete(before, name)
			delete(after, name)
		}
	}
	return !maps.EqualFunc(before, after, maps.Equal)
}

// planConfigurationStop decides whether a configuration change needs a stop
// and whether that stop is authorized. A permitted stop also mounts any
// changed Live files.
func planConfigurationStop(live *api.Instance, desired manifest.InstanceSpec, owned []ownership.Field,
	liveFiles []string, allowPower, networkChanged, launchChanged bool,
) (bool, error) {
	if live.StatusCode != api.Running {
		return false, nil
	}
	if desired.PowerState != "Stopped" && !networkChanged && !launchChanged &&
		!restartFilesChanged(live, desired.Incus, owned, liveFiles) &&
		liveFileUpdatePending(live, desired.Incus, liveFiles) {
		return false, ErrLiveFileUpdate
	}
	filesChanged := fileDevicesChanged(live, desired.Incus, owned)
	if !filesChanged && !networkChanged && !launchChanged {
		return false, nil
	}
	if allowPower && desired.PowerState != "Unmanaged" &&
		(desired.PowerState == "Stopped" || (desired.AllowRestart != nil && *desired.AllowRestart)) {
		return true, nil
	}
	if networkChanged {
		return false, ErrNetworkChange
	}
	if filesChanged {
		return false, ErrFileUpdatePending
	}
	return false, ErrUnsupported
}
