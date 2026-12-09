package bootstrap

import (
	"reflect"
	"testing"

	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/ownership"
)

func TestFallbackNetworkReusesPlanInTheEffectiveScope(t *testing.T) {
	plan := LivePlan{Resources: []PlannedChange{
		{Kind: "Network", Name: "services", Scope: "default", Action: "create"},
		{Kind: "Instance", Name: "workload", Scope: "example", Action: "create"},
	}}
	if !plan.includesNetwork("default", "services") {
		t.Fatal("fallback should reuse the declared network's planned creation")
	}
	if plan.includesNetwork("example", "services") || plan.includesNetwork("example", "workload") {
		t.Fatal("fallback must still observe a different native network")
	}
}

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
