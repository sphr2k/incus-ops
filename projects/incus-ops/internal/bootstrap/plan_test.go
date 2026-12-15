package bootstrap

import (
	"reflect"
	"testing"

	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/ownership"
)

func TestBootstrapPlanSharesManagedOverrideRemovals(t *testing.T) {
	live := api.ConfigMap{
		"limits.memory":              "1536MiB",
		"security.protection.delete": "true",
		"boot.autostart":             "true",
	}
	desired := map[string]string{"boot.autostart": "false"}
	var fields []incusapi.BootstrapFieldChange
	for _, change := range ownership.InstanceLimitChanges(live, &desired) {
		fields = append(fields, incusapi.BootstrapFieldChange{
			Field: change.Key, Before: change.Before, After: change.After,
		})
	}
	want := []incusapi.BootstrapFieldChange{
		{Field: "limits.memory", Before: "1536MiB", After: ""},
		{Field: "boot.autostart", Before: "true", After: "false"},
		{Field: "security.protection.delete", Before: "true", After: ""},
	}
	if !reflect.DeepEqual(fields, want) {
		t.Fatalf("bootstrap plan must reuse ownership removals: %+v", fields)
	}
}
