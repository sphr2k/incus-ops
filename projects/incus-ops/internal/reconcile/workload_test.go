package reconcile

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
)

func TestDeclaredWorkloadReplansCreateWithCurrentDesired(t *testing.T) {
	a, f, store, rev, _ := testApplier(t)
	ctx := t.Context()
	instance := desiredInstance()
	f.change(func(s *fixture) {
		s.intercept = func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method == http.MethodPost && r.URL.Path == "/1.0/instances" {
				s.loseResponse = true
				s.accept(w)
				return true
			}
			return false
		}
	})
	if err := a.Instance(ctx, instance, rev); !errors.Is(err, ErrRecovery) {
		t.Fatalf("expected interrupted create: %v", err)
	}
	next, err := store.Activate(ctx, rev, strings.Repeat("c", 40))
	if err != nil {
		t.Fatal(err)
	}
	cfg := map[string]string{"limits.cpu": "3"}
	instance.Spec.Incus.Config = &cfg
	serveAuthoritativeOperations(f, `{"running":[{"id":"00000000-0000-4000-8000-000000000001","status_code":103}]}`)
	a = freshApplier(t, a, store)
	f.change(func(s *fixture) {
		s.beforeMutation = func(*http.Request) { t.Error("mutation reached Incus while the create outcome was unresolved") }
	})
	if err := a.Instance(ctx, instance, next); !errors.Is(err, ErrRecovery) {
		t.Fatalf("active operation should hold the create: %v", err)
	}
	serveAuthoritativeOperations(f, "{}")
	f.change(func(s *fixture) { s.beforeMutation = nil })
	if err := a.Instance(ctx, instance, next); err != nil {
		t.Fatal(err)
	}
	f.change(func(s *fixture) {
		if s.workload.Config["limits.cpu"] != "3" || s.workload.StatusCode != api.Running || s.changeCount != 2 {
			t.Fatalf("expected one create with current desired and one start, got %d writes", s.changeCount)
		}
	})
}

func TestDeclaredWorkloadSupersedesInterruptedStop(t *testing.T) {
	for _, applied := range []bool{false, true} {
		t.Run(map[bool]string{false: "not-applied", true: "applied"}[applied], func(t *testing.T) {
			a, f, store, rev, _ := testApplier(t)
			ctx := t.Context()
			instance := desiredInstance()
			if err := a.Instance(ctx, instance, rev); err != nil {
				t.Fatal(err)
			}
			second, err := store.Activate(ctx, rev, strings.Repeat("b", 40))
			if err != nil {
				t.Fatal(err)
			}
			f.change(func(s *fixture) {
				if applied {
					s.loseResponse = true
					return
				}
				s.intercept = func(w http.ResponseWriter, r *http.Request) bool {
					if r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/state") {
						s.loseResponse = true
						s.accept(w)
						return true
					}
					return false
				}
			})
			if err := a.power(ctx, instanceKey, second, "Stopped", nil); !errors.Is(err, ErrRecovery) {
				t.Fatalf("expected interrupted stop: %v", err)
			}
			next, err := store.Activate(ctx, second, strings.Repeat("c", 40))
			if err != nil {
				t.Fatal(err)
			}
			serveAuthoritativeOperations(f, "{}")
			a = freshApplier(t, a, store)
			if err := a.Instance(ctx, instance, next); err != nil {
				t.Fatal(err)
			}
			want := 2
			if applied {
				want += 2
			}
			f.change(func(s *fixture) {
				if s.workload.StatusCode != api.Running || s.changeCount != want {
					t.Fatalf("expected Running and %d writes, got %v and %d", want, s.workload.StatusCode, s.changeCount)
				}
			})
		})
	}
}

func TestDeclaredVolumeRecoverOnlyAfterAuthoritativeAbsence(t *testing.T) {
	a, f, store, rev, _ := testApplier(t)
	ctx := t.Context()
	volume := manifest.StorageVolume{Metadata: manifest.Metadata{Project: project, Name: volumeName},
		Spec: manifest.StorageVolumeSpec{Pool: pool, Incus: manifest.StorageVolumeFields{ContentType: "filesystem"}}}
	if err := a.Volume(ctx, volume, rev); err != nil {
		t.Fatal(err)
	}
	before, err := store.Get(ctx, volumeKey)
	if err != nil {
		t.Fatal(err)
	}
	f.change(func(s *fixture) {
		s.volume = nil
		s.intercept = func(w http.ResponseWriter, r *http.Request) bool {
			if strings.HasPrefix(r.URL.Path, "/1.0/certificates/") {
				replyError(w, http.StatusForbidden)
				return true
			}
			return false
		}
	})
	if err := a.Volume(ctx, volume, rev); !errors.Is(err, journal.ErrOwnership) {
		t.Fatalf("restricted absence should not create a replacement: %v", err)
	}
	serveAuthoritativeOperations(f, "{}")
	a = freshApplier(t, a, store)
	if err := a.Volume(ctx, volume, rev); err != nil {
		t.Fatal(err)
	}
	after, err := store.Get(ctx, volumeKey)
	if err != nil || after.Applied == nil || after.Applied.Marker.Resource == before.Applied.Marker.Resource {
		t.Fatalf("expected a fresh incarnation after observed absence: %+v, %v", after, err)
	}
}

func TestDeclaredInstanceAdoptsUnambiguousIncarnation(t *testing.T) {
	a, f, _, rev, _ := testApplier(t)
	instance := desiredInstance()
	instance.Spec.Incus.Source = nil
	incarnation := uuid.NewString()
	f.change(func(s *fixture) {
		s.workload = &api.Instance{InstancePut: api.InstancePut{Config: api.ConfigMap{
			"volatile.uuid": incarnation, "limits.cpu": "2", "user.foreign": "preserve",
		}}, Name: name, Project: project, CreatedAt: time.Now(), Type: "container", StatusCode: api.Running}
	})
	serveAuthoritativeOperations(f, "{}")
	if err := a.Instance(t.Context(), instance, rev); err != nil {
		t.Fatal(err)
	}
	f.change(func(s *fixture) {
		if s.workload.Config["volatile.uuid"] != incarnation || s.workload.Config["limits.cpu"] != "1" ||
			s.workload.Config["user.foreign"] != "" || s.changeCount != 2 {
			t.Fatalf("expected adoption and in-place configuration, got %d writes", s.changeCount)
		}
	})
}

func TestDeclaredVolumeObservesUpdateAfterLostResponse(t *testing.T) {
	a, f, store, rev, _ := testApplier(t)
	ctx := t.Context()
	volume := manifest.StorageVolume{Metadata: manifest.Metadata{Project: project, Name: volumeName},
		Spec: manifest.StorageVolumeSpec{Pool: pool, Incus: manifest.StorageVolumeFields{ContentType: "filesystem"}}}
	if err := a.Volume(ctx, volume, rev); err != nil {
		t.Fatal(err)
	}
	before, err := store.Get(ctx, volumeKey)
	if err != nil || before.Applied == nil {
		t.Fatalf("seed owned volume: %v", err)
	}
	description := "updated volume"
	volume.Spec.Incus.Description = &description
	f.change(func(s *fixture) { s.loseResponse = true })
	if err := a.Volume(ctx, volume, rev); !errors.Is(err, ErrRecovery) {
		t.Fatalf("lost update response returned %v", err)
	}
	serveAuthoritativeOperations(f, "{}")
	a = freshApplier(t, a, store)
	for range 2 {
		if err := a.Volume(ctx, volume, rev); err != nil {
			t.Fatal(err)
		}
	}
	after, err := store.Get(ctx, volumeKey)
	if err != nil || after.Applied == nil || after.Applied.Marker.Resource != before.Applied.Marker.Resource ||
		after.Applied.VolumeCreatedAt != before.Applied.VolumeCreatedAt {
		t.Fatalf("response loss changed volume ownership or incarnation: %v", err)
	}
	f.change(func(s *fixture) {
		if s.changeCount != 2 || s.volume.Description != description {
			t.Fatalf("observed volume update was replayed: %d writes", s.changeCount)
		}
	})
}

func TestPowerRechecksIncarnationAfterPreflight(t *testing.T) {
	a, f, _, rev, _ := testApplier(t)
	ctx := t.Context()
	instance := desiredInstance()
	instance.Spec.PowerState = "Stopped"
	if err := a.Instance(ctx, instance, rev); err != nil {
		t.Fatal(err)
	}
	before := func(context.Context) error {
		f.change(func(s *fixture) { s.workload.Config["volatile.uuid"] = uuid.NewString() })
		return nil
	}
	if err := a.applyPower(ctx, instanceKey, rev, "Running", nil, before, false, false); !errors.Is(err, journal.ErrStale) {
		t.Fatalf("start after replacement: %v", err)
	}
	f.change(func(s *fixture) {
		if s.workload.StatusCode != api.Stopped || s.changeCount != 1 {
			t.Fatal("replacement was started")
		}
	})
}
