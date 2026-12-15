package engine

import (
	"slices"
	"testing"

	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
	"github.com/sphr2k/incus-ops/internal/reconcile"
)

// The declared activation of a static file survives staging: only files of
// projections declared Live are named to the applier, including every file of
// a Live tree.
func TestStaticFileActivationReachesTheApplier(t *testing.T) {
	devices := map[string]map[string]string{"root": {"type": "disk", "path": "/", "pool": "fast"}}
	n := node{
		instance: &manifest.Instance{Spec: manifest.InstanceSpec{Incus: manifest.InstanceFields{Type: api.InstanceTypeContainer, Devices: &devices}}},
		config: &manifest.CompiledInstanceConfig{StaticFiles: []manifest.StaticFileProjection{
			{Target: "/etc/app/config.yaml", Activation: policy.ActivationRestart, Content: "restart"},
			{Target: "/etc/app/ca.pem", Activation: policy.ActivationLive, Content: "live"},
			{Target: "/etc/app/tree", Activation: policy.ActivationLive, IsTree: true, Files: map[string]string{"a": "1", "b/c": "2"}},
			{Target: "/etc/app/plain", Content: "undeclared"},
		}},
	}
	if err := n.selectFiles([]string{"fast"}); err != nil {
		t.Fatal(err)
	}
	want := []string{fileDeviceName("/etc/app/ca.pem"), fileDeviceName("/etc/app/tree/a"), fileDeviceName("/etc/app/tree/b/c")}
	got := n.liveFileDevices()
	slices.Sort(want)
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("live file devices = %v, want %v", got, want)
	}
	projected := map[string]map[string]string{}
	projectFileDevice(projected, "fast", "/etc/app/ca.pem", "source")
	if _, ok := projected[fileDeviceName("/etc/app/ca.pem")]; !ok || len(projected) != 1 {
		t.Fatalf("the named device is not the one that is mounted: %v", projected)
	}
}

// A blocked Live static file is reported under its own reason, distinct from
// a Restart file waiting for authorization.
func TestBlockedLiveStaticFileHasItsOwnReason(t *testing.T) {
	if got := statusReason(reconcile.ErrLiveFileUpdate); got != "live_file_update_unsupported" {
		t.Fatalf("reason = %q", got)
	}
	if got := statusReason(reconcile.ErrFileUpdatePending); got != "file_update_pending" {
		t.Fatalf("reason = %q", got)
	}
}
