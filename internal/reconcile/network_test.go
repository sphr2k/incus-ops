package reconcile

import (
	"errors"
	"testing"

	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/ownership"
)

func TestExistingInstanceNetworkRequiresExplicitMigration(t *testing.T) {
	devices := api.DevicesMap{
		"eth0": {"type": "nic", "network": "services", "ipv4.address": "10.1.2.3"},
	}
	live := &api.Instance{ExpandedDevices: devices, InstancePut: api.InstancePut{Devices: devices}}
	owned := []ownership.Field{{Kind: ownership.Device, Name: "eth0"}}
	desired := manifest.InstanceSpec{NetworkRef: &manifest.NetworkReference{Kind: manifest.NetworkKind, Name: "services"}, IPv4Address: "10.1.2.3"}
	if err := checkNetworkChange(live, desired, owned); err != nil {
		t.Fatal(err)
	}
	for _, change := range []manifest.InstanceSpec{
		{NetworkRef: &manifest.NetworkReference{Kind: manifest.NetworkKind, Name: "other"}},
		{NetworkRef: desired.NetworkRef, IPv4Address: "10.1.2.4"},
		{},
	} {
		if err := checkNetworkChange(live, change, owned); !errors.Is(err, ErrNetworkChange) {
			t.Fatalf("network change was admitted: %v", err)
		}
	}
}
