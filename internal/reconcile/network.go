package reconcile

import (
	"errors"
	"slices"

	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/ownership"
)

var ErrNetworkChange = errors.New("changing an existing instance network requires an authorized migration")

func checkNetworkChange(live *api.Instance, desired manifest.InstanceSpec, owned []ownership.Field) error {
	if live == nil {
		return nil
	}
	current := live.ExpandedDevices["eth0"]
	attached := slices.Contains(owned, ownership.Field{Kind: ownership.Device, Name: "eth0"})
	if desired.NetworkRef == nil {
		if attached && live.Devices["eth0"]["type"] == "nic" {
			return ErrNetworkChange
		}
		return nil
	}
	if current["type"] != "nic" || current["network"] != desired.NetworkRef.Name ||
		current["ipv4.address"] != desired.IPv4Address || current["ipv6.address"] != desired.IPv6Address {
		return ErrNetworkChange
	}
	return nil
}
