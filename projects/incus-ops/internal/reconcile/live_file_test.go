package reconcile

import (
	"errors"
	"net/http"
	"testing"

	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

// A static file is mounted read-only and cannot be replaced while the instance
// runs. One declared Live therefore blocks with a typed reason; it never turns
// into a restart, even when a restart is authorized. The same change on a
// Restart file takes the authorized restart.
func TestChangedLiveStaticFileBlocksInsteadOfRestarting(t *testing.T) {
	a, f, _, rev, _ := testApplier(t)
	ctx := t.Context()
	const device = "ops-file-0123456789abcdef01234567"
	f.change(func(s *fixture) {
		s.extraRoute = func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path != "/1.0/profiles/default" {
				return false
			}
			reply(w, http.StatusOK, api.Profile{Name: "default"})
			return true
		}
	})
	allow := true
	desired := func(source string) manifest.Instance {
		instance := desiredInstance()
		instance.Spec.AllowRestart = &allow
		instance.Spec.Incus.Devices = &map[string]map[string]string{device: {
			"type": "disk", "pool": pool, "source": source, "path": "/etc/app/ca.pem", "readonly": "true", "required": "true",
		}}
		return instance
	}
	state := func() (status api.StatusCode, source string, changes int) {
		f.change(func(s *fixture) {
			status, source, changes = s.workload.StatusCode, s.workload.Devices[device]["source"], s.changeCount
		})
		return
	}

	if err := a.Instance(ctx, desired("content-1"), rev); err != nil {
		t.Fatal(err)
	}
	_, _, converged := state()

	live := a.WithLiveFiles([]string{device})
	if err := live.Instance(ctx, desired("content-1"), rev); err != nil {
		t.Fatalf("unchanged Live file: %v", err)
	}
	if err := live.Instance(ctx, desired("content-2"), rev); !errors.Is(err, ErrLiveFileUpdate) {
		t.Fatalf("changed Live static file returned %v", err)
	}
	if status, source, changes := state(); status != api.Running || source != "content-1" || changes != converged {
		t.Fatalf("blocked Live update touched the instance: %v %q, %d changes", status, source, changes-converged)
	}

	// Declared Restart, the same change is applied by the authorized restart.
	if err := a.Instance(ctx, desired("content-2"), rev); err != nil {
		t.Fatal(err)
	}
	if status, source, changes := state(); status != api.Running || source != "content-2" || changes == converged {
		t.Fatalf("Restart file was not applied: %v %q", status, source)
	}

	// When a Restart file changes as well, that restart is due anyway and
	// mounts the Live content with it; its own authorization decides.
	const restartDevice = "ops-file-fedcba9876543210fedcba98"
	mixed := func(liveSource, restartSource string, allowRestart bool) manifest.Instance {
		instance := desired(liveSource)
		instance.Spec.AllowRestart = &allowRestart
		(*instance.Spec.Incus.Devices)[restartDevice] = map[string]string{
			"type": "disk", "pool": pool, "source": restartSource, "path": "/etc/app/config.yaml", "readonly": "true", "required": "true",
		}
		return instance
	}
	if err := a.Instance(ctx, mixed("content-2", "restart-1", true), rev); err != nil {
		t.Fatal(err)
	}
	if err := live.Instance(ctx, mixed("content-4", "restart-2", false), rev); !errors.Is(err, ErrFileUpdatePending) {
		t.Fatalf("Restart file change without authorization returned %v", err)
	}
	if err := live.Instance(ctx, mixed("content-4", "restart-2", true), rev); err != nil {
		t.Fatalf("authorized restart did not coalesce the Live file: %v", err)
	}
	f.change(func(s *fixture) {
		if s.workload.StatusCode != api.Running || s.workload.Devices[device]["source"] != "content-4" || s.workload.Devices[restartDevice]["source"] != "restart-2" {
			t.Fatalf("coalesced restart left devices %v", s.workload.Devices)
		}
	})

	// A stopped instance is not running the old content: the Live file is
	// applied without a block.
	stopped := desired("content-3")
	stopped.Spec.PowerState = "Stopped"
	if err := live.Instance(ctx, stopped, rev); err != nil {
		t.Fatalf("Live file on an instance being stopped: %v", err)
	}
	if status, source, _ := state(); status != api.Stopped || source != "content-3" {
		t.Fatalf("stopped instance did not receive the Live file: %v %q", status, source)
	}
}

// Static siblings inside a sensitive Live tree travel in the launch contract.
// Only a difference under a Live root counts, including added and removed
// files; Restart trees and unrelated paths never block.
func TestStaticSiblingChangeUnderLiveRootIsDetected(t *testing.T) {
	roots := []string{"/etc/gateway", "/run/app/token"}
	started := map[string]string{"/etc/gateway/routes.yaml": "v1", "/etc/gatewayx/other": "a", "/etc/restart/config": "r1"}
	for _, test := range []struct {
		name    string
		desired map[string]string
		want    bool
	}{
		{"unchanged", map[string]string{"/etc/gateway/routes.yaml": "v1", "/etc/gatewayx/other": "a", "/etc/restart/config": "r1"}, false},
		{"content changed under a Live root", map[string]string{"/etc/gateway/routes.yaml": "v2", "/etc/gatewayx/other": "a", "/etc/restart/config": "r1"}, true},
		{"file added under a Live root", map[string]string{"/etc/gateway/routes.yaml": "v1", "/etc/gateway/new.yaml": "n", "/etc/gatewayx/other": "a", "/etc/restart/config": "r1"}, true},
		{"file removed under a Live root", map[string]string{"/etc/gatewayx/other": "a", "/etc/restart/config": "r1"}, true},
		{"only a Restart tree changed", map[string]string{"/etc/gateway/routes.yaml": "v1", "/etc/gatewayx/other": "a", "/etc/restart/config": "r2"}, false},
		{"only a path with a similar prefix changed", map[string]string{"/etc/gateway/routes.yaml": "v1", "/etc/gatewayx/other": "b", "/etc/restart/config": "r1"}, false},
	} {
		if got := liveStaticChanged(started, test.desired, roots); got != test.want {
			t.Errorf("%s: changed = %t, want %t", test.name, got, test.want)
		}
	}
	if liveStaticChanged(map[string]string{"/a": "1"}, map[string]string{"/a": "2"}, nil) {
		t.Error("a change without any Live root was reported")
	}
}
