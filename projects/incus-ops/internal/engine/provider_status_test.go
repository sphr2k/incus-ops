package engine

import (
	"errors"
	"testing"
	"time"

	"github.com/sphr2k/incus-ops/internal/deploymentstatus"
	"github.com/sphr2k/incus-ops/internal/material"
)

// A SecretProvider is reported from the reconciler's last read of its source.
// Without any read there is no evidence, and the declaration stays accepted.
func TestProviderReadbackFollowsTheLastRead(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	recent := now.Add(-time.Minute)
	for _, test := range []struct {
		name          string
		read          material.SourceRead
		known         bool
		state, reason string
	}{
		{"never read", material.SourceRead{}, false, deploymentstatus.Verified, "provider_unread"},
		{"read", material.SourceRead{At: recent}, true, deploymentstatus.Verified, "provider_read"},
		{"read long ago", material.SourceRead{At: now.Add(-providerMaxAge - time.Minute)}, true, deploymentstatus.Pending, "provider_read_stale"},
		{"denied", material.SourceRead{At: recent, Err: material.ErrSourceDenied}, true, deploymentstatus.Unhealthy, "provider_denied"},
		{"key missing", material.SourceRead{At: recent, Err: material.ErrSourceMissing}, true, deploymentstatus.Unhealthy, "provider_denied"},
		{"unavailable", material.SourceRead{At: recent, Err: material.ErrSourceUnavailable}, true, deploymentstatus.Pending, "provider_unavailable"},
		{"other failure", material.SourceRead{At: recent, Err: errors.New("synthetic")}, true, deploymentstatus.Pending, "provider_unavailable"},
	} {
		if got := providerCondition(test.read, test.known, now); got.State != test.state || got.Reason != test.reason {
			t.Errorf("%s: %+v, want %s/%s", test.name, got, test.state, test.reason)
		}
	}
}
