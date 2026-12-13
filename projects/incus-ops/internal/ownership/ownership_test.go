package ownership

import (
	"bytes"
	"errors"
	"maps"
	"slices"
	"testing"

	"github.com/lxc/incus/v7/shared/api"
	"github.com/sphr2k/incus-ops/internal/manifest"
)

func TestManagedInstanceOwnsLocalFieldsAndLeavesInheritedValues(t *testing.T) {
	live := api.Instance{Type: string(api.InstanceTypeContainer), InstancePut: api.InstancePut{
		Config: api.ConfigMap{
			"limits.cpu": "9", "limits.memory": "512MiB", "user.local": "remove",
			"volatile.test": "native", "image.os": "native", "user.incus-ops.owner": "managed",
		},
		Devices: api.DevicesMap{
			"root":  {"type": "disk", "path": "/", "pool": "local", "size": "20GiB", "limits.read": "1MiB"},
			"extra": {"type": "disk", "path": "/extra", "pool": "local", "source": "data"},
		},
		Description: "local description",
		Profiles:    []string{"default"},
		Restore:     "never",
		Stateful:    true,
	},
		ExpandedConfig:  api.ConfigMap{"limits.memory": "512MiB", "security.nesting": "true", "limits.processes": "200"},
		ExpandedDevices: api.DevicesMap{"inherited": {"type": "nic", "network": "bridge"}},
	}
	config := map[string]string{"limits.cpu": "2", "security.nesting": "true", "limits.processes": "300"}
	devices := map[string]map[string]string{"inherited": {"type": "nic", "network": "bridge"}}
	desired := manifest.InstanceFields{Type: api.InstanceTypeContainer, Config: &config, Devices: &devices}
	planned, fields, changed, err := PlanManagedInstance(live, desired, nil)
	if err != nil || !changed {
		t.Fatalf("plan changed = %v, error %v", changed, err)
	}
	wantConfig := api.ConfigMap{
		"limits.cpu": "2", "limits.processes": "300", "volatile.test": "native",
		"image.os": "native", "user.incus-ops.owner": "managed",
	}
	if !maps.Equal(planned.Config, wantConfig) || planned.Devices["extra"] != nil || planned.Devices["inherited"] != nil ||
		!maps.Equal(planned.Devices["root"], map[string]string{"type": "disk", "path": "/", "pool": "local", "size": "20GiB"}) ||
		planned.Restore != "" || planned.Stateful || !slices.Equal(planned.Profiles, []string{"default"}) || planned.Description != "" {
		t.Fatalf("incorrect native merge: %+v", planned)
	}
	if live.Devices["extra"] == nil || live.Config["limits.cpu"] != "9" {
		t.Fatal("planning mutated the original GET")
	}

	want, err := InstanceProjection(planned, fields)
	if err != nil {
		t.Fatal(err)
	}
	observed := planned
	observed.Config = maps.Clone(planned.Config)
	observed.Config["user.local"] = "drift"
	got, err := InstanceProjection(observed, fields)
	if err != nil || bytes.Equal(got, want) {
		t.Fatal("verification ignored an unrecorded local setting that failed removal")
	}
	live.InstancePut = planned
	_, secondFields, changed, err := PlanManagedInstance(live, desired, fields)
	if err != nil || changed || !slices.Equal(secondFields, fields) {
		t.Fatalf("second pass changed=%t fields=%v err=%v", changed, secondFields, err)
	}
}

func TestManagedInstanceDistinguishesDefaultProfileFromExplicitEmpty(t *testing.T) {
	live := api.Instance{InstancePut: api.InstancePut{Profiles: []string{"local"}}}
	payload, _, changed, err := PlanManagedInstance(live, manifest.InstanceFields{}, nil)
	if err != nil || !changed || !slices.Equal(payload.Profiles, []string{"default"}) {
		t.Fatalf("default profiles: %v, %t, %v", payload.Profiles, changed, err)
	}
	empty := []string{}
	payload, _, changed, err = PlanManagedInstance(live, manifest.InstanceFields{Profiles: &empty}, nil)
	if err != nil || !changed || payload.Profiles == nil || len(payload.Profiles) != 0 {
		t.Fatalf("explicit empty profiles: %#v, %t, %v", payload.Profiles, changed, err)
	}
}

func TestManagedInstanceRestoresOCIImageDefaultsAndKeepsGeneratedFields(t *testing.T) {
	launch := map[string]string{"type": "disk", "path": "/ops-launch", "source": "contracts"}
	live := api.Instance{InstancePut: api.InstancePut{
		Config: api.ConfigMap{
			"image.type": "oci", "volatile.container.oci": "true", "oci.entrypoint": "/ops-init",
			"oci.uid": "1000", "oci.gid": "9000", "oci.cwd": "/image",
		},
		Devices: api.DevicesMap{"ops-launch": launch},
	}}
	defaults := api.ConfigMap{"oci.entrypoint": "/bin/app", "oci.uid": "1000", "oci.gid": "1000"}
	// The profile provides oci.cwd, so the local override can be removed.
	spec := manifest.InstanceFields{
		Config:  &map[string]string{"oci.entrypoint": "/ops-init", "boot.autostart": "false"},
		Devices: &map[string]map[string]string{"ops-launch": launch},
	}
	payload, fields, changed, err := PlanManagedInstance(live, spec, nil, defaults)
	if err != nil || !changed || payload.Config["oci.uid"] != "1000" || payload.Config["oci.gid"] != "1000" ||
		payload.Config["oci.cwd"] != "" || payload.Config["oci.entrypoint"] != "/ops-init" ||
		payload.Config["boot.autostart"] != "false" || !maps.Equal(payload.Devices["ops-launch"], launch) {
		t.Fatalf("OCI defaults plan: %+v, %t, %v", payload, changed, err)
	}
	live.InstancePut = payload
	_, secondFields, changed, err := PlanManagedInstance(live, spec, fields, defaults)
	if err != nil || changed || !slices.Equal(secondFields, fields) {
		t.Fatalf("OCI second pass changed=%t fields=%v err=%v", changed, secondFields, err)
	}
}

func TestVolumePlanResetsDescriptionAndKeepsStorageFacts(t *testing.T) {
	live := api.StorageVolume{Type: "custom", ContentType: "filesystem", StorageVolumePut: api.StorageVolumePut{
		Description: "local",
		Config: api.ConfigMap{
			"size": "5GiB", "user.other": "keep", "volatile.uuid": "native",
			"initial.uid": "1000", "block.filesystem": "ext4", "user.incus-ops.owner": "managed",
		},
		Restore: "never",
	}}
	desired := manifest.StorageVolumeFields{ContentType: "filesystem"}
	payload, fields, changed, err := PlanVolume(live, desired, nil)
	want := api.ConfigMap{
		"size": "5GiB", "user.other": "keep", "volatile.uuid": "native", "initial.uid": "1000",
		"block.filesystem": "ext4", "user.incus-ops.owner": "managed",
	}
	if err != nil || !changed || !maps.Equal(payload.Config, want) || payload.Restore != "" || payload.Description != "" {
		t.Fatalf("incorrect volume plan %+v, %v, %v", payload, changed, err)
	}
	live.StorageVolumePut = payload
	_, secondFields, changed, err := PlanVolume(live, desired, fields)
	if err != nil || changed || !slices.Equal(secondFields, fields) {
		t.Fatalf("volume second pass changed=%t fields=%v err=%v", changed, secondFields, err)
	}
	_, _, _, err = PlanVolume(live, manifest.StorageVolumeFields{ContentType: "block"}, fields)
	if !errors.Is(err, ErrImmutableChange) {
		t.Fatalf("content type change returned %v", err)
	}
}

func TestVolumeNativeConfigDoesNotRequireOwnershipOrUpdate(t *testing.T) {
	live := api.StorageVolume{Type: "custom", ContentType: "filesystem", StorageVolumePut: api.StorageVolumePut{
		Config: api.ConfigMap{"security.shifted": "true", "volatile.idmap.last": "[]", "volatile.idmap.next": "[]"},
	}}
	payload, fields, changed, err := PlanVolume(live, manifest.StorageVolumeFields{ContentType: "filesystem"}, nil)
	if err != nil || changed || len(fields) != 0 || !maps.Equal(payload.Config, live.Config) {
		t.Fatalf("native volume config produced drift: %+v, %v, %v", payload, fields, err)
	}
}
