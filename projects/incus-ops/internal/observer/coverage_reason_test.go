package observer

import "testing"

func TestOnlyACompleteScopeIsResyncing(t *testing.T) {
	if got := coverageReason("resyncing", true, ""); got != "resyncing" {
		t.Fatalf("complete scope: %q", got)
	}
	if got := coverageReason("resyncing", false, "unknown_location"); got != "unknown_location" {
		t.Fatalf("held scope became %q", got)
	}
	if got := coverageReason("resyncing", false, ""); got != "resyncing" {
		t.Fatalf("scope without a cause: %q", got)
	}
	if got := coverageReason("disconnected", false, "unknown_location"); got != "disconnected" {
		t.Fatalf("other reasons replace the cause: %q", got)
	}
}
