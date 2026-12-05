package reconcile

import (
	"context"
	"errors"
	"maps"
	"slices"

	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/ownership"
)

var ErrNetworkChange = errors.New("network attachment change needs an explicit cutover")

// checkNetworkDevice allows installing the declared NIC at instance creation.
// Adding, removing or changing an existing attachment is a separate operation.
func (a *Applier) checkNetworkDevice(ctx context.Context, live *api.Instance, desired manifest.InstanceFields, owned []ownership.Field) error {
	var expected map[string]string
	if desired.Devices != nil {
		expected = (*desired.Devices)[manifest.NetworkDevice]
	}
	if expected == nil {
		if slices.Contains(owned, ownership.Field{Kind: ownership.Device, Name: manifest.NetworkDevice}) {
			return ErrNetworkChange
		}
		return nil
	}
	if live != nil && (!maps.Equal(live.Devices[manifest.NetworkDevice], expected) ||
		!maps.Equal(live.ExpandedDevices[manifest.NetworkDevice], expected)) {
		return ErrNetworkChange
	}
	profiles := []string{"default"}
	if desired.Profiles != nil {
		profiles = *desired.Profiles
	} else if live != nil {
		profiles = live.Profiles
	}
	for _, name := range profiles {
		profile, _, err := a.native.GetProfile(ctx, name)
		if err != nil || profile == nil {
			return ErrNetworkChange
		}
		for key, device := range profile.Devices {
			if key == manifest.NetworkDevice || (device["type"] == "nic" &&
				(device["name"] == "" || device["name"] == expected["name"])) {
				return ErrNetworkChange
			}
		}
	}
	return nil
}
