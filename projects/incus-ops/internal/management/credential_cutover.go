package management

import (
	"maps"
	"slices"
	"strings"

	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

// The reconciler holds every provider credential and the broker none. A
// deployment bootstrapped before that cutover has the provider token volumes
// mounted in the broker. The upgrade worker moves them while both roles are
// stopped; the role hash is taken over the layout before the move, so a
// staged plan identifies a role on either side of it.
const (
	credentialRoot = "/ops-credentials"
	credentialsArg = "-credentials-dir"
)

func credentialDevice(pool, volume string) map[string]string {
	return map[string]string{"type": "disk", "pool": pool, "source": volume, "path": credentialRoot + "/" + volume, "readonly": "true"}
}

// rolePool is the pool of the role's bootstrap volumes. Other mounts, such as
// a metrics volume adopted from an earlier layout, may live elsewhere.
func rolePool(devices api.DevicesMap) string {
	for _, name := range slices.Sorted(maps.Keys(devices)) {
		if device := devices[name]; device["type"] == "disk" && device["pool"] != "" && strings.HasPrefix(device["source"], "ops-") {
			return device["pool"]
		}
	}
	return ""
}

// credentialVolumes names the provider credential volumes declared by the
// plan's desired snapshot. The plan's identity is verified where the plan is
// scheduled and executed; this only reads the declaration.
func credentialVolumes(p Plan) ([]string, error) {
	set, err := manifest.DecodeSnapshot(p.Snapshot)
	if err != nil {
		return nil, errUpgrade
	}
	return set.ProviderCredentialVolumes(), nil
}

func cloneDevices(devices api.DevicesMap) api.DevicesMap {
	result := make(api.DevicesMap, len(devices))
	for name, device := range devices {
		result[name] = maps.Clone(device)
	}
	return result
}

// moveCredentials returns the role as it is after the cutover: the reconciler
// mounts every provider credential volume and names its credential root, and
// the broker mounts none. It is idempotent.
func moveCredentials(mode string, argv []string, devices api.DevicesMap, volumes []string) ([]string, api.DevicesMap, error) {
	devices = cloneDevices(devices)
	pool := rolePool(devices)
	if pool == "" {
		return nil, nil, errUpgrade
	}
	for _, volume := range volumes {
		device, mounted := devices[volume]
		if mounted && !maps.Equal(device, credentialDevice(device["pool"], volume)) {
			// The name is taken by something that is not this credential mount.
			return nil, nil, errUpgrade
		}
		if mode == "reconcile" && !mounted {
			devices[volume] = credentialDevice(pool, volume)
		}
		if mode == "broker" {
			delete(devices, volume)
		}
	}
	if mode == "reconcile" && !namesCredentialRoot(argv) {
		if slices.Contains(argv, credentialsArg) {
			return nil, nil, errUpgrade
		}
		argv = append(slices.Clone(argv), credentialsArg, credentialRoot)
	}
	return argv, devices, nil
}

// beforeCredentialMove returns the role as it was before the cutover. It is
// the inverse of moveCredentials and leaves an unmoved role unchanged.
func beforeCredentialMove(mode string, argv []string, devices api.DevicesMap, volumes []string) ([]string, api.DevicesMap) {
	devices = cloneDevices(devices)
	pool := rolePool(devices)
	for _, volume := range volumes {
		device, mounted := devices[volume]
		if mode == "reconcile" && mounted && maps.Equal(device, credentialDevice(device["pool"], volume)) {
			delete(devices, volume)
		}
		if mode == "broker" && !mounted && pool != "" {
			devices[volume] = credentialDevice(pool, volume)
		}
	}
	if mode == "reconcile" && namesCredentialRoot(argv) {
		argv = slices.Clone(argv[:len(argv)-2])
	}
	return argv, devices
}

// namesCredentialRoot reports whether the reconciler's last argument names
// its credential root, which is where the cutover and bootstrap put it.
func namesCredentialRoot(argv []string) bool {
	return len(argv) >= 2 && argv[len(argv)-2] == credentialsArg && argv[len(argv)-1] == credentialRoot
}

// credentialsMoved verifies the cutover on a live role.
func credentialsMoved(live *api.Instance, mode string, volumes []string) bool {
	argv, err := roleArgs(live, mode)
	if err != nil {
		return false
	}
	wantArgv, wantDevices, err := moveCredentials(mode, argv, live.Devices, volumes)
	return err == nil && slices.Equal(argv, wantArgv) && maps.EqualFunc(live.Devices, wantDevices, maps.Equal)
}
