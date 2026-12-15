package initwrap

import (
	"testing"
	"time"

	"github.com/sphr2k/incus-ops/internal/policy"
)

// The broker judges a startup by the window that policy.StartupWindow opens
// at issue time. A guest that resolves and then runs its preStart steps must
// finish within that window, and the wait before an unconfirmed run is judged
// must not be shorter than the guest's own preparation.
func TestStartupWindowCoversGuestPreparation(t *testing.T) {
	preparation := startupBudget + time.Duration(maxPreStartTotalSec)*time.Second
	if preparation > policy.StartupPreparation {
		t.Fatalf("resolve and preStart budgets take %s, policy allows %s", preparation, policy.StartupPreparation)
	}
	if policy.StartupWindow < preparation+policy.StartupNativeMargin {
		t.Fatalf("startup window %s does not cover preparation %s and the native start margin %s",
			policy.StartupWindow, preparation, policy.StartupNativeMargin)
	}
}
