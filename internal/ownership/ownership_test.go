package ownership

import (
	"bytes"
	"errors"
	"slices"
	"testing"

	"github.com/lxc/incus/v7/shared/api"
	"github.com/sphr2k/incus-ops/internal/manifest"
)

func TestInstancePlanPreservesForeignConfigRepairsOwnedDriftAndRemovesReleasedFields(t *testing.T) {
	live := api.Instance{Type: string(api.InstanceTypeContainer), InstancePut: api.InstancePut{
		Config: api.ConfigMap{"limits.cpu": "9", "limits.memory": "512MiB", "user.foreign": "keep", "volatile.test": "native"},
		Devices: api.DevicesMap{
			"app":     {"type": "disk", "path": "/old", "pool": "test", "source": "data"},
			"foreign": {"type": "disk", "path": "/foreign", "pool": "test", "source": "external"},
		},
		Description: "external description",
		Profiles:    []string{"base", "external"},
		Restore:     "never",
		Stateful:    true,
	}}
	wantedConfig := map[string]string{"limits.cpu": "2"}
	wantedDevices := map[string]map[string]string{"app": {"type": "disk", "path": "/new", "pool": "test", "source": "data"}}
	desired := manifest.InstanceFields{Type: api.InstanceTypeContainer, Config: &wantedConfig, Devices: &wantedDevices}
	last := []Field{{Config, "limits.cpu"}, {Config, "limits.memory"}, {Device, "app"}}

	planned, next, changed, err := PlanInstance(live, desired, last)
	if err != nil || !changed {
		t.Fatalf("plan changed = %v, error %v", changed, err)
	}
	if planned.Config["limits.cpu"] != "2" || planned.Config["user.foreign"] != "keep" ||
		planned.Config["volatile.test"] != "native" || planned.Devices["foreign"]["source"] != "external" ||
		planned.Devices["app"]["path"] != "/new" || planned.Restore != "" || planned.Stateful ||
		!slices.Equal(planned.Profiles, live.Profiles) || planned.Description != live.Description {
		t.Fatalf("incorrect native merge: %+v", planned)
	}
	if _, found := planned.Config["limits.memory"]; found {
		t.Fatal("released owned field was retained")
	}
	if !slices.Equal(next, []Field{{Config, "limits.cpu"}, {Device, "app"}}) {
		t.Fatalf("incorrect ownership: %+v", next)
	}
	if live.Devices["app"]["path"] != "/old" || live.Config["limits.cpu"] != "9" {
		t.Fatal("planning mutated the original GET")
	}

	verify := ProjectionFields(last, next)
	want, err := InstanceProjection(planned, verify)
	if err != nil {
		t.Fatal(err)
	}
	observed := planned
	observed.Config["limits.memory"] = "512MiB"
	got, err := InstanceProjection(observed, verify)
	if err != nil || bytes.Equal(got, want) {
		t.Fatal("verification ignored a failed field removal")
	}
	delete(observed.Config, "limits.memory")
	observed.Config["user.foreign"] = "changed externally"
	got, err = InstanceProjection(observed, verify)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatal("verification included an unrelated local field")
	}

	live.InstancePut = planned
	_, _, changed, err = PlanInstance(live, desired, next)
	if err != nil || changed {
		t.Fatalf("converged plan changed = %v, error %v", changed, err)
	}
}

func TestForeignFieldsAreNeverClaimedImplicitly(t *testing.T) {
	live := api.Instance{Type: string(api.InstanceTypeContainer),
		ExpandedConfig: api.ConfigMap{"limits.memory": "512MiB"},
		ExpandedDevices: api.DevicesMap{
			"root": {"type": "disk", "pool": "elsewhere", "path": "/"},
		},
		InstancePut: api.InstancePut{
			Config: api.ConfigMap{"limits.cpu": "2"}, Profiles: []string{"first", "second"},
		},
	}
	wanted := map[string]string{"limits.cpu": "2", "limits.memory": "512MiB"}
	desired := manifest.InstanceFields{Type: api.InstanceTypeContainer, Config: &wanted}
	_, owned, changed, err := PlanInstance(live, desired, nil)
	if err != nil || len(owned) != 0 || changed {
		t.Fatalf("foreign matching values changed or acquired: %v, %v, %v", owned, changed, err)
	}
	wanted["limits.memory"] = "1GiB"
	_, _, _, err = PlanInstance(live, desired, nil)
	var conflict *ConflictError
	if !errors.As(err, &conflict) || conflict.Field != (Field{Config, "limits.memory"}) {
		t.Fatalf("expected inherited config conflict: %v", err)
	}
	devices := map[string]map[string]string{"root": {"type": "disk", "pool": "test", "path": "/"}}
	_, _, _, err = PlanInstance(live, manifest.InstanceFields{Devices: &devices}, nil)
	if !errors.As(err, &conflict) || conflict.Field != (Field{Device, "root"}) {
		t.Fatalf("expected inherited device conflict: %v", err)
	}
	changedOrder := []string{"second", "first"}
	_, _, _, err = PlanInstance(live, manifest.InstanceFields{Profiles: &changedOrder}, nil)
	if !errors.As(err, &conflict) || conflict.Field != (Field{Kind: Profiles}) {
		t.Fatalf("expected ordered profile conflict: %v", err)
	}
}

func TestVolumePlanKeepsUnownedDataAndCannotChangeContentType(t *testing.T) {
	live := api.StorageVolume{Type: "custom", ContentType: "filesystem", StorageVolumePut: api.StorageVolumePut{
		Config: api.ConfigMap{"size": "5GiB", "user.other": "kept"}, Restore: "never",
	}}
	desiredConfig := map[string]string{"size": "10GiB"}
	fields := []Field{{Config, "size"}}

	got, _, changed, err := PlanVolume(live, manifest.StorageVolumeFields{ContentType: "filesystem", Config: &desiredConfig}, fields)
	if err != nil || !changed || got.Config["size"] != "10GiB" || got.Config["user.other"] != "kept" || got.Restore != "" {
		t.Fatalf("incorrect volume plan %+v, %v, %v", got, changed, err)
	}
	_, _, _, err = PlanVolume(live, manifest.StorageVolumeFields{ContentType: "block"}, fields)
	if !errors.Is(err, ErrImmutableChange) {
		t.Fatalf("content type change returned %v", err)
	}
}
