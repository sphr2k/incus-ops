package reconcile

import (
	"errors"
	"maps"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
)

// declaredVolume is the custom volume declared with the given deletion policy.
func declaredVolume(policy string) manifest.StorageVolume {
	size := map[string]string{"size": "20MiB"}
	return manifest.StorageVolume{Metadata: manifest.Metadata{Project: project, Name: volumeName},
		Spec: manifest.StorageVolumeSpec{Pool: pool, DeletionPolicy: policy,
			Incus: manifest.StorageVolumeFields{ContentType: "filesystem", Config: &size}}}
}

// prunableVolumeDaemon counts custom volume DELETE requests and reports the
// snapshot list as empty. With loseResponse set, the volume is deleted but
// the answer never arrives, which is the lost response of a DELETE.
func prunableVolumeDaemon(daemon *fixture) *int {
	deletes := new(int)
	daemon.change(func(f *fixture) {
		previous := f.intercept
		f.intercept = func(w http.ResponseWriter, r *http.Request) bool {
			switch r.URL.Path {
			case volumePath + "/" + volumeName + "/snapshots":
				reply(w, http.StatusOK, []string{})
				return true
			case volumePath + "/" + volumeName:
				if r.Method == http.MethodDelete {
					*deletes++
					f.volume = nil
					f.volumeETag++
					if f.loseResponse {
						f.loseResponse = false
						return true
					}
					reply(w, http.StatusOK, nil)
					return true
				}
			}
			return previous != nil && previous(w, r)
		}
	})
	return deletes
}

// A volume is deleted only with the Delete policy last applied to it. The
// policy written by the applied declaration is the only evidence.
func TestCustomVolumeDeletionFollowsAppliedPolicy(t *testing.T) {
	for _, policy := range []string{"Retain", "Delete"} {
		t.Run(policy, func(t *testing.T) {
			ctx := t.Context()
			a, daemon, _, rev, _ := testApplier(t)
			deletes := prunableVolumeDaemon(daemon)
			if err := a.Volume(ctx, declaredVolume(policy), rev); err != nil {
				t.Fatal(err)
			}
			deletable, err := a.Deletable(ctx, volumeKey, rev)
			if err != nil || deletable != (policy == "Delete") {
				t.Fatalf("applied %s observed deletable=%t: %v", policy, deletable, err)
			}
			err = a.PruneVolume(ctx, volumeKey, rev)
			if policy == "Retain" {
				if !errors.Is(err, ErrUnsupported) || deleteCount(daemon, deletes) != 0 {
					t.Fatalf("retained volume was pruned: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if deleteCount(daemon, deletes) != 1 {
				t.Fatal("applied Delete did not remove the volume exactly once")
			}
			if still, err := a.Deletable(ctx, volumeKey, rev); err != nil || still {
				t.Fatalf("pruned volume kept deletion authority: %t, %v", still, err)
			}
		})
	}
}

// A volume that never recorded the key, carries another marker, or is in use
// by a native user is never deleted.
func TestCustomVolumeDeletionRequiresKeyMarkerAndNoUsers(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*fixture)
		want   error
	}{
		{"legacy volume without key", func(f *fixture) { delete(f.volume.Config, deletionPolicyKey) }, ErrUnsupported},
		{"unknown policy value", func(f *fixture) { f.volume.Config[deletionPolicyKey] = "Maybe" }, ErrUnsupported},
		{"foreign marker", func(f *fixture) { f.volume.Config["user.incus-ops.resource-id"] = uuid.NewString() }, journal.ErrOwnership},
		{"used by an instance", func(f *fixture) { f.volume.UsedBy = []string{"/1.0/instances/app"} }, ErrUnsupported},
		{"protected against deletion", func(f *fixture) { f.volume.Config["security.protection.delete"] = "true" }, ErrUnsupported},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			a, daemon, _, rev, _ := testApplier(t)
			deletes := prunableVolumeDaemon(daemon)
			if err := a.Volume(ctx, declaredVolume("Delete"), rev); err != nil {
				t.Fatal(err)
			}
			daemon.change(tc.mutate)
			if err := a.PruneVolume(ctx, volumeKey, rev); !errors.Is(err, tc.want) {
				t.Fatalf("PruneVolume returned %v, want %v", err, tc.want)
			}
			if deleteCount(daemon, deletes) != 0 {
				t.Fatal("a volume without authority was deleted")
			}
		})
	}
}

// Instances go first: a volume with a native user waits, and is deleted once
// the user is gone and the declaration remains absent.
func TestCustomVolumeWaitsForItsUsers(t *testing.T) {
	ctx := t.Context()
	a, daemon, _, rev, _ := testApplier(t)
	deletes := prunableVolumeDaemon(daemon)
	if err := a.Volume(ctx, declaredVolume("Delete"), rev); err != nil {
		t.Fatal(err)
	}
	daemon.change(func(f *fixture) { f.volume.UsedBy = []string{"/1.0/instances/app"} })
	if err := a.PruneVolume(ctx, volumeKey, rev); !errors.Is(err, ErrUnsupported) || deleteCount(daemon, deletes) != 0 {
		t.Fatalf("volume with a user was deleted: %v", err)
	}
	daemon.change(func(f *fixture) { f.volume.UsedBy = nil })
	if err := a.PruneVolume(ctx, volumeKey, rev); err != nil || deleteCount(daemon, deletes) != 1 {
		t.Fatalf("volume without users was not deleted: %v", err)
	}
}

// A lost DELETE response leaves the outcome open. The name is reused before
// the next attempt, and the replacement is never a name-only delete target.
func TestLostVolumeDeleteResponseNeverReachesReplacement(t *testing.T) {
	ctx := t.Context()
	a, daemon, _, rev, _ := testApplier(t)
	deletes := prunableVolumeDaemon(daemon)
	if err := a.Volume(ctx, declaredVolume("Delete"), rev); err != nil {
		t.Fatal(err)
	}
	var original map[string]string
	daemon.change(func(f *fixture) {
		original = maps.Clone(f.volume.Config)
		f.loseResponse = true
	})
	if err := a.PruneVolume(ctx, volumeKey, rev); !errors.Is(err, ErrRecovery) {
		t.Fatalf("lost delete response returned %v", err)
	}
	daemon.change(func(f *fixture) {
		config := maps.Clone(original)
		config["user.incus-ops.resource-id"] = uuid.NewString()
		f.volume = &api.StorageVolume{StorageVolumePut: api.StorageVolumePut{Config: config},
			Name: volumeName, Type: "custom", ContentType: "filesystem", Project: project, CreatedAt: time.Now().UTC().Add(time.Hour)}
		f.volumeETag++
	})
	if err := a.PruneVolume(ctx, volumeKey, rev); !errors.Is(err, journal.ErrOwnership) {
		t.Fatalf("replacement was targeted: %v", err)
	}
	if deleteCount(daemon, deletes) != 1 {
		t.Fatal("a name-only delete was replayed against the replacement")
	}
	daemon.change(func(f *fixture) {
		if f.volume == nil {
			t.Fatal("replacement volume was removed")
		}
	})
}

// Authority is recomputed on every attempt. Without fresh authority nothing is
// deleted, and once it returns the same applied incarnation may be pruned.
func TestPruneDeletesNothingWithoutFreshAuthority(t *testing.T) {
	ctx := t.Context()
	a, daemon, store, rev, allowed := testApplier(t)
	deletes := prunableVolumeDaemon(daemon)
	if err := a.Volume(ctx, declaredVolume("Delete"), rev); err != nil {
		t.Fatal(err)
	}
	allowed.Store(false)
	if _, err := a.Deletable(ctx, volumeKey, rev); !errors.Is(err, ErrGuard) {
		t.Fatalf("stale evidence was observed: %v", err)
	}
	if err := a.PruneVolume(ctx, volumeKey, rev); !errors.Is(err, ErrGuard) || deleteCount(daemon, deletes) != 0 {
		t.Fatalf("stale evidence deleted or passed: %v", err)
	}
	off, err := New(a.native, store, a.guard, Options{})
	if err != nil {
		t.Fatal(err)
	}
	allowed.Store(true)
	if err := off.PruneVolume(ctx, volumeKey, rev); !errors.Is(err, ErrGuard) || deleteCount(daemon, deletes) != 0 {
		t.Fatalf("prune without power authority deleted: %v", err)
	}
	if err := a.PruneVolume(ctx, volumeKey, rev); err != nil || deleteCount(daemon, deletes) != 1 {
		t.Fatalf("resumed authority did not recompute eligibility: %v", err)
	}
}

// The key is drift when it is missing or differs from the declared policy. An
// update writes it even when nothing else changed, in both directions.
func TestDeletionKeyDriftIsWrittenByUpdate(t *testing.T) {
	for _, observed := range []string{"", "Retain", "Delete"} {
		for _, declared := range []string{"Retain", "Delete"} {
			if observed == declared {
				continue
			}
			t.Run("instance observed="+observed+" declared="+declared, func(t *testing.T) {
				ctx := t.Context()
				a, daemon, _, rev, _ := testApplier(t)
				prunableDaemon(daemon, uuid.NewString())
				if err := a.Instance(ctx, disposableInstance(declared), rev); err != nil {
					t.Fatal(err)
				}
				daemon.change(func(f *fixture) { setKey(f.workload.Config, deletionPolicyKey, observed) })
				before := changeTotal(daemon)
				if err := a.Instance(ctx, disposableInstance(declared), rev); err != nil {
					t.Fatal(err)
				}
				daemon.change(func(f *fixture) {
					if f.workload.Config[deletionPolicyKey] != declared || f.changeCount != before+1 {
						t.Fatalf("drift left key %q after %d writes", f.workload.Config[deletionPolicyKey], f.changeCount-before)
					}
				})
			})
		}
	}
	for _, observed := range []string{"", "Retain", "Delete"} {
		for _, declared := range []string{"Retain", "Delete"} {
			if observed == declared {
				continue
			}
			t.Run("volume observed="+observed+" declared="+declared, func(t *testing.T) {
				ctx := t.Context()
				a, daemon, _, rev, _ := testApplier(t)
				prunableVolumeDaemon(daemon)
				if err := a.Volume(ctx, declaredVolume(declared), rev); err != nil {
					t.Fatal(err)
				}
				daemon.change(func(f *fixture) { setKey(f.volume.Config, deletionPolicyKey, observed) })
				if err := a.Volume(ctx, declaredVolume(declared), rev); err != nil {
					t.Fatal(err)
				}
				daemon.change(func(f *fixture) {
					if f.volume.Config[deletionPolicyKey] != declared {
						t.Fatalf("drift left volume key %q", f.volume.Config[deletionPolicyKey])
					}
				})
			})
		}
	}
}

// Until the update succeeds the previously written key stays effective, so a
// rejected policy change grants no new deletion permission.
func TestOldDeletionKeyStaysEffectiveUntilUpdateSucceeds(t *testing.T) {
	ctx := t.Context()
	a, daemon, _, rev, _ := testApplier(t)
	deletes := prunableDaemon(daemon, uuid.NewString())
	if err := a.Instance(ctx, disposableInstance("Retain"), rev); err != nil {
		t.Fatal(err)
	}
	daemon.change(func(f *fixture) { f.rejectUpdate = true })
	if err := a.Instance(ctx, disposableInstance("Delete"), rev); !errors.Is(err, journal.ErrStale) {
		t.Fatalf("rejected update returned %v", err)
	}
	if deletable, err := a.Deletable(ctx, instanceKey, rev); err != nil || deletable {
		t.Fatalf("rejected Delete change granted deletion: %t, %v", deletable, err)
	}
	if err := a.Prune(ctx, instanceKey, rev, nil, func() error { return nil }); !errors.Is(err, ErrUnsupported) || deleteCount(daemon, deletes) != 0 {
		t.Fatalf("retained key was pruned after a rejected update: %v", err)
	}
	if err := a.Instance(ctx, disposableInstance("Delete"), rev); err != nil {
		t.Fatal(err)
	}
	if deletable, err := a.Deletable(ctx, instanceKey, rev); err != nil || !deletable {
		t.Fatalf("applied Delete change was not observed: %t, %v", deletable, err)
	}
}

func setKey(config map[string]string, key, value string) {
	if value == "" {
		delete(config, key)
		return
	}
	config[key] = value
}

func changeTotal(daemon *fixture) int {
	var count int
	daemon.change(func(f *fixture) { count = f.changeCount })
	return count
}
