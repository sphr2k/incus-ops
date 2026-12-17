package main

import (
	"testing"

	"github.com/sphr2k/incus-ops/internal/deploymentstatus"
)

func TestReconciliationTextNamesRefusedDevice(t *testing.T) {
	got := reconciliationText(deploymentstatus.Condition{
		State:  deploymentstatus.Pending,
		Reason: "native_change_failed",
		Detail: `Invalid device "ops-secret-0123456789ab": Attaching disks not backed by a pool is forbidden`,
	})
	want := `Pending native_change_failed: Invalid device "ops-secret-0123456789ab": Attaching disks not backed by a pool is forbidden`
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if plain := reconciliationText(deploymentstatus.Condition{State: deploymentstatus.Healthy, Reason: "ok"}); plain != "Healthy ok" {
		t.Fatalf("plain condition rendered %q", plain)
	}
}
