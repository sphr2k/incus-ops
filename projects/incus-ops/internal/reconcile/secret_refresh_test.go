package reconcile

import (
	"context"
	"testing"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

func TestBoundRefreshRequiresAllRestartPermissions(t *testing.T) {
	allow := true
	spec := manifest.InstanceSpec{PowerState: "Running", AllowRestart: &allow}
	refresh := &BoundRefresh{ConsumeRestart: func(context.Context) (bool, error) { return true, nil }}
	if !refresh.restartAllowed(spec, true, true) ||
		refresh.restartAllowed(spec, false, true) || refresh.restartAllowed(spec, true, false) {
		t.Fatal("restart gate did not require a running instance and power authorization")
	}
	readOnly := &BoundRefresh{}
	if readOnly.restartAllowed(spec, true, true) {
		t.Fatal("read-only refresh could restart the instance")
	}
	allow = false
	if refresh.restartAllowed(spec, true, true) {
		t.Fatal("scheduled restart bypassed lifecycle permission")
	}
}
