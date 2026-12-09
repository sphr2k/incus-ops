package reconcile

import (
	"testing"

	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/journal"
)

func TestLaunchDevicesSkipsTmpfsDeviceForShmRoots(t *testing.T) {
	vols := &LaunchVolumes{
		cfg: LaunchConfig{
			Pool:      "local",
			Wrapper:   "ops-launch-wrapper",
			Contracts: "ops-launch-contracts",
			Sockets:   "ops-sockets",
		},
	}
	launch := journal.Launch{BindingID: "bind-1", Contract: "abc"}
	inst := &api.Instance{
		InstancePut: api.InstancePut{
			Config: api.ConfigMap{"oci.uid": "65532", "oci.gid": "65532"},
		},
		ExpandedConfig: api.ConfigMap{"oci.uid": "65532", "oci.gid": "65532"},
	}
	devices, err := launchDevices(vols, launch, inst, nil, true, []string{"/dev/shm/envoy-gateway/resources"})
	if err != nil {
		t.Fatalf("launchDevices failed: %v", err)
	}
	for name, dev := range devices {
		if dev["source"] == "tmpfs:" {
			t.Fatalf("unexpected tmpfs: disk device %s for /dev/shm mount root", name)
		}
	}

	// Non-/dev/shm mount roots still receive a tmpfs: disk device.
	devices2, err := launchDevices(vols, launch, inst, nil, true, []string{"/etc/envoy-gateway/resources"})
	if err != nil {
		t.Fatalf("launchDevices failed: %v", err)
	}
	foundTmpfs := false
	for _, dev := range devices2 {
		if dev["source"] == "tmpfs:" && dev["path"] == "/etc/envoy-gateway/resources" {
			foundTmpfs = true
		}
	}
	if !foundTmpfs {
		t.Fatal("expected tmpfs: disk device for non-/dev/shm mount root")
	}
}
