package bootstrap

import "testing"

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
