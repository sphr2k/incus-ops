package reconcile

import (
	"errors"
	"slices"

	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/ownership"
)

var ErrNetworkChange = errors.New("changing an existing instance network requires an authorized migration")

func networkChanged(live *api.Instance, desired manifest.InstanceSpec, owned []ownership.Field) bool {
	if live == nil {
		return false
	}
	current := live.ExpandedDevices["eth0"]
	attached := slices.Contains(owned, ownership.Field{Kind: ownership.Device, Name: "eth0"})
	if desired.NetworkRef == nil {
		return attached && live.Devices["eth0"]["type"] == "nic"
	}
	return current["type"] != "nic" || current["network"] != desired.NetworkRef.Name ||
		current["ipv4.address"] != desired.IPv4Address || current["ipv6.address"] != desired.IPv6Address
}

func networkChangeAllowed(desired manifest.InstanceSpec, allowPower bool) bool {
	return allowPower && desired.PowerState != "Unmanaged" &&
		desired.AllowRestart != nil && *desired.AllowRestart
}

func checkNetworkChange(live *api.Instance, desired manifest.InstanceSpec, owned []ownership.Field, allowPower bool) error {
	if !networkChanged(live, desired, owned) {
		return nil
	}
	if !networkChangeAllowed(desired, allowPower) {
		return ErrNetworkChange
	}
	return nil
}
