package main

import (
	"reflect"
	"testing"

	"github.com/sphr2k/incus-ops/internal/bootstrap"
	"github.com/sphr2k/incus-ops/internal/incusapi"
)

func TestReviewActionsSurfaceAbsentManagedOverrides(t *testing.T) {
	plan := bootstrap.LivePlan{Resources: []bootstrap.PlannedChange{{
		Kind: "Instance", Name: "reconciler", Scope: "home", Action: "update",
		Fields: []incusapi.BootstrapFieldChange{
			{Field: "limits.memory", Before: "1536MiB", After: ""},
			{Field: "security.protection.delete", Before: "true", After: ""},
			{Field: "boot.autostart", Before: "true", After: "false"},
		},
	}}}
	actions, blockers := reviewActions(plan)
	want := []string{
		"update Instance home/reconciler",
		`remove home/reconciler limits.memory (was "1536MiB")`,
		`remove home/reconciler security.protection.delete (was "true")`,
		`change home/reconciler boot.autostart "true" → "false"`,
	}
	if len(blockers) != 0 || !reflect.DeepEqual(actions, want) {
		t.Fatalf("unexpected preview actions: %+v blockers=%v", actions, blockers)
	}
}
