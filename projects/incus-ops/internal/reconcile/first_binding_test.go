package reconcile

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
)

func TestFirstBindingHoldRecoversLostResponse(t *testing.T) {
	for _, path := range []string{"/1.0/instances/" + name, "/1.0/instances/" + name + "/state"} {
		t.Run(path, func(t *testing.T) {
			a, f, store, initial, _ := testApplier(t)
			ctx := t.Context()
			desired := desiredInstance()
			restart := false
			desired.Spec.RestartOnCrash = &restart
			if err := a.Instance(ctx, desired, initial); err != nil {
				t.Fatal(err)
			}
			original, err := store.Get(ctx, instanceKey)
			if err != nil || original.Applied == nil || !original.Started {
				t.Fatalf("seed running one-shot instance: %v", err)
			}
			f.change(func(s *fixture) {
				s.workload.Config["image.type"] = "oci"
				s.workload.Config["user.foreign"] = "keep"
				s.workload.ExpandedConfig = s.workload.Config
				s.workload.Devices = api.DevicesMap{"data": {"type": "disk", "path": "/data", "source": "fixture"}}
			})
			rev, err := store.ActivateSnapshotWithBindings(ctx, initial, strings.Repeat("b", 40), 1, []manifest.Identity{instanceKey})
			if err != nil {
				t.Fatal(err)
			}
			allow := true
			for _, permissions := range []struct{ power, restart bool }{{true, false}, {false, true}} {
				a.options.AllowPower = permissions.power
				desired.Spec.AllowRestart = &permissions.restart
				if err := a.StageInstance(ctx, desired, rev); !errors.Is(err, ErrBindingRestartDisabled) {
					t.Fatalf("hold should require power and restart permission: %v", err)
				}
			}
			f.change(func(s *fixture) {
				if s.changeCount != 2 || s.workload.StatusCode != api.Running {
					t.Fatal("denied hold mutated the workload")
				}
				originalHook := s.beforeMutation
				s.beforeMutation = func(r *http.Request) {
					originalHook(r)
					if r.URL.Path == path {
						s.loseResponse = true
						s.beforeMutation = originalHook
					}
				}
			})
			a.options.AllowPower = true
			desired.Spec.AllowRestart = &allow
			if err := a.StageInstance(ctx, desired, rev); !errors.Is(err, journal.ErrUncertain) {
				t.Fatalf("expected a lost native response: %v", err)
			}
			if err := a.StageInstance(ctx, desired, rev); err != nil {
				t.Fatalf("recover and finish the hold: %v", err)
			}
			entry, err := store.Get(ctx, instanceKey)
			if err != nil || entry.Pending != nil || entry.Applied == nil || entry.Launch != nil ||
				entry.Applied.Marker.Resource != original.Applied.Marker.Resource || entry.Started {
				t.Fatalf("hold did not preserve ownership and re-arm the one-shot workload: %v", err)
			}
			f.change(func(s *fixture) {
				if s.changeCount != 4 || !HeldOCIInstance(s.workload) || s.workload.Config["user.foreign"] != "keep" ||
					s.workload.Config["limits.cpu"] != "1" || s.workload.Devices["data"]["source"] != "fixture" {
					t.Fatal("hold changed unrelated state or replayed a mutation")
				}
			})
			cancel, err := store.ActivateSnapshotWithBindings(ctx, rev, strings.Repeat("c", 40), 1, nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := a.RevokeBound(ctx, instanceKey, cancel); err != nil {
				t.Fatalf("cancel held binding before launch: %v", err)
			}
			f.change(func(s *fixture) {
				if s.changeCount != 4 || !HeldOCIInstance(s.workload) {
					t.Fatal("canceling a held binding must keep it stopped without another write")
				}
			})
		})
	}
}
