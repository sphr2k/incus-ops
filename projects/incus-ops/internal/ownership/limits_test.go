package ownership

import (
	"reflect"
	"testing"

	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

func TestInstanceLimitChangesReportRemovalsWithAbsentDesired(t *testing.T) {
	live := api.ConfigMap{
		"limits.memory":              "1536MiB",
		"security.protection.delete": "true",
		"boot.autostart":             "true",
		"user.foreign":               "keep",
	}
	changes := InstanceLimitChanges(live, nil)
	want := []LimitChange{
		{Key: "limits.memory", Before: "1536MiB", After: ""},
		{Key: "boot.autostart", Before: "true", After: ""},
		{Key: "security.protection.delete", Before: "true", After: ""},
	}
	if !reflect.DeepEqual(changes, want) {
		t.Fatalf("unexpected removals: %+v", changes)
	}
	desired := map[string]string{"boot.autostart": "false"}
	changes = InstanceLimitChanges(live, &desired)
	want = []LimitChange{
		{Key: "limits.memory", Before: "1536MiB", After: ""},
		{Key: "boot.autostart", Before: "true", After: "false"},
		{Key: "security.protection.delete", Before: "true", After: ""},
	}
	if !reflect.DeepEqual(changes, want) {
		t.Fatalf("unexpected mixed changes: %+v", changes)
	}
}

func TestPlanManagedInstanceRemovesBroaderAlwaysOwnedOverrides(t *testing.T) {
	live := api.Instance{Type: string(api.InstanceTypeContainer), InstancePut: api.InstancePut{
		Config: api.ConfigMap{
			"security.protection.delete": "true",
			"boot.autostart":             "true",
			"user.foreign":               "keep",
			"volatile.test":              "native",
		},
	}}
	desired := manifest.InstanceFields{Type: api.InstanceTypeContainer}
	planned, next, changed, err := PlanManagedInstance(live, desired, nil)
	if err != nil || !changed {
		t.Fatalf("plan changed = %v, error %v", changed, err)
	}
	if _, found := planned.Config["security.protection.delete"]; found {
		t.Fatal("protection override survived")
	}
	if _, found := planned.Config["boot.autostart"]; found {
		t.Fatal("boot.autostart override survived")
	}
	if planned.Config["user.foreign"] != "" || planned.Config["volatile.test"] != "native" {
		t.Fatalf("unexpected declarable and native config: %+v", planned.Config)
	}
	if !reflect.DeepEqual(next, []Field{
		{Config, "boot.autostart"},
		{Config, "security.protection.delete"},
		{Config, "user.foreign"},
	}) {
		t.Fatalf("incorrect ownership after removal: %+v", next)
	}
}
