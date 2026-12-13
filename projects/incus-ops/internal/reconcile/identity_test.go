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

func TestDeclaredInstanceRenameRecovery(t *testing.T) {
	a, daemon, store, rev, _ := testApplier(t)
	ctx := t.Context()
	instance := desiredInstance()
	instance.Spec.PowerState = "Stopped"
	const renamed = "renamed-workload"
	var collision, duplicate, originalLost, unrestricted bool
	var renamedWrites int
	incarnation := uuid.NewString()
	daemon.change(func(f *fixture) {
		f.intercept = func(w http.ResponseWriter, r *http.Request) bool {
			switch {
			case r.URL.Path == "/1.0/projects/"+project && !unrestricted:
				reply(w, http.StatusOK, api.Project{Name: project, ProjectPut: api.ProjectPut{Config: api.ConfigMap{"restricted": "true"}}})
			case r.Method == http.MethodGet && r.URL.Path == "/1.0/instances/"+name && f.workload != nil && f.workload.Name == name:
				f.workload.Config["volatile.uuid"] = incarnation
				return false
			case r.URL.Path == "/1.0/instances/"+name && f.workload != nil && f.workload.Name == renamed:
				if collision {
					w.Header().Set("ETag", f.instanceTag())
					reply(w, http.StatusOK, api.Instance{Name: name, Project: project})
				} else {
					replyError(w, http.StatusNotFound)
				}
			case r.URL.Path == "/1.0/instances/"+renamed && f.workload != nil && f.workload.Name == renamed:
				if r.Method == http.MethodGet {
					w.Header().Set("ETag", f.instanceTag())
					reply(w, http.StatusOK, f.workload)
				} else if r.Method == http.MethodPost {
					post := decode[api.InstancePost](t, r)
					if post.Name != name || collision || duplicate || originalLost {
						t.Error("unsafe rename was dispatched")
					}
					f.workload.Name = post.Name
					renamedWrites++
					f.accept(w)
				} else {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					replyError(w, http.StatusBadRequest)
				}
			case r.URL.Path == "/1.0/instances" && r.Method == http.MethodGet && f.workload != nil && f.workload.Name == renamed:
				copy := *f.workload
				copy.Name = "clone"
				copy.Config = maps.Clone(copy.Config)
				if !duplicate {
					copy.Config["volatile.uuid"] = uuid.NewString()
				}
				items := []api.Instance{copy}
				if !originalLost {
					items = append(items, *f.workload)
				}
				if collision {
					items = append(items, api.Instance{Name: name, Project: project, InstancePut: api.InstancePut{Config: api.ConfigMap{}}})
				}
				reply(w, http.StatusOK, items)
			default:
				return false
			}
			return true
		}
		beforeMutation := f.beforeMutation
		f.beforeMutation = func(r *http.Request) {
			if r.URL.Path != "/1.0/instances/"+renamed {
				beforeMutation(r)
			}
		}
	})
	if err := a.Instance(ctx, instance, rev); err != nil {
		t.Fatal(err)
	}
	before, err := store.Get(ctx, instanceKey)
	if err != nil || before.Applied == nil || before.Applied.NativeUUID != incarnation {
		t.Fatalf("journal did not record UUID: %+v, %v", before.Applied, err)
	}
	for _, tc := range []struct {
		name                                             string
		collision, duplicate, originalLost, unrestricted bool
		want                                             error
	}{
		{name: "duplicate UUID", duplicate: true, want: journal.ErrOwnership},
		{name: "copy alone", originalLost: true, want: journal.ErrOwnership},
		{name: "occupied name", collision: true, want: ErrNameConflict},
		{name: "backup import can preserve UUID", unrestricted: true, want: journal.ErrOwnership},
		{name: "name free"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			daemon.change(func(f *fixture) {
				f.workload.Name = renamed
				collision, duplicate, originalLost, unrestricted = tc.collision, tc.duplicate, tc.originalLost, tc.unrestricted
			})
			if err := a.RestoreInstanceName(ctx, instanceKey, rev); !errors.Is(err, tc.want) {
				t.Fatalf("restore name returned %v, want %v", err, tc.want)
			}
			daemon.change(func(f *fixture) {
				if tc.want == nil {
					if renamedWrites != 1 || f.workload.Name != name || f.workload.Config["volatile.uuid"] != incarnation {
						t.Fatalf("rename did not restore original: name=%s writes=%d", f.workload.Name, renamedWrites)
					}
				} else if renamedWrites != 0 || f.workload.Name != renamed {
					t.Fatal("blocked rename mutated the native instance")
				}
				if f.changeCount != 1 {
					t.Fatalf("unexpected create, update or power write: %d writes", f.changeCount)
				}
			})
		})
	}
	after, err := store.Get(ctx, instanceKey)
	if err != nil || after.Applied == nil || after.Applied.ID != before.Applied.ID || after.Applied.Marker != before.Applied.Marker {
		t.Fatalf("rename changed durable ownership: %+v, %v", after.Applied, err)
	}
}

func TestVolumeIdentityRefusesCopiedClaims(t *testing.T) {
	marker := journal.Marker{Controller: uuid.New(), Source: uuid.New(), Resource: uuid.New(), Desired: journal.Hash([]byte("spec"))}
	for _, createdAt := range []time.Time{time.Time{}, time.Unix(100, 0).UTC()} {
		original := api.StorageVolume{Name: volumeName, Project: project, Type: "custom", CreatedAt: createdAt,
			StorageVolumePut: api.StorageVolumePut{Config: marker.Values()}}
		copy := original
		copy.Name = "clone"
		for _, inventory := range [][]api.StorageVolume{{original, copy}, {copy}} {
			if err := checkVolumeClaims(inventory, volumeKey, &original, marker); !errors.Is(err, journal.ErrOwnership) {
				t.Fatalf("matching or missing timestamps must not resolve copied markers: %v", err)
			}
		}
		if err := checkVolumeClaims([]api.StorageVolume{original}, volumeKey, &original, marker); err != nil {
			t.Fatalf("exact-name inventory disagreement: %v", err)
		}
	}
}

func TestCreateRequiresInventoryBeyondNameMiss(t *testing.T) {
	a, daemon, _, rev, _ := testApplier(t)
	daemon.change(func(f *fixture) {
		f.intercept = func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method == http.MethodGet && r.URL.Path == "/1.0/instances" {
				replyError(w, http.StatusServiceUnavailable)
				return true
			}
			return false
		}
	})
	if err := a.Instance(t.Context(), desiredInstance(), rev); !errors.Is(err, ErrRead) {
		t.Fatalf("partial inventory led to %v", err)
	}
	daemon.change(func(f *fixture) {
		if f.changeCount != 0 {
			t.Fatal("name miss with unavailable inventory dispatched a mutation")
		}
	})
}

func TestVolumeRejectsReplacementAtItsDeclaredName(t *testing.T) {
	a, daemon, store, rev, _ := testApplier(t)
	ctx := t.Context()
	desired := manifest.StorageVolume{Metadata: manifest.Metadata{Project: project, Name: volumeName},
		Spec: manifest.StorageVolumeSpec{Pool: pool, DeletionPolicy: "Retain",
			Incus: manifest.StorageVolumeFields{ContentType: "filesystem"}}}
	if err := a.Volume(ctx, desired, rev); err != nil {
		t.Fatal(err)
	}
	entry, err := store.Get(ctx, volumeKey)
	if err != nil || entry.Applied == nil || entry.Applied.VolumeCreatedAt == "" {
		t.Fatalf("volume creation time was not recorded: %+v, %v", entry.Applied, err)
	}
	daemon.change(func(f *fixture) {
		// Copy the entire config to the replacement at the same name.
		f.volume.CreatedAt = f.volume.CreatedAt.Add(time.Second)
	})
	description := "declared configuration"
	desired.Spec.Incus.Description = &description
	if err := a.Volume(ctx, desired, rev); !errors.Is(err, journal.ErrOwnership) {
		t.Fatalf("replacement carrying original markers returned %v", err)
	}
	daemon.change(func(f *fixture) {
		if f.changeCount != 1 || f.volume.Description != "" {
			t.Fatal("replacement received an update")
		}
	})
}

func TestVolumeNoopDoesNotDependOnPoolInventory(t *testing.T) {
	a, daemon, _, rev, _ := testApplier(t)
	ctx := t.Context()
	desired := manifest.StorageVolume{Metadata: manifest.Metadata{Project: project, Name: volumeName},
		Spec: manifest.StorageVolumeSpec{Pool: pool, DeletionPolicy: "Retain",
			Incus: manifest.StorageVolumeFields{ContentType: "filesystem"}}}
	if err := a.Volume(ctx, desired, rev); err != nil {
		t.Fatal(err)
	}
	var lists int
	daemon.change(func(f *fixture) {
		f.intercept = func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method != http.MethodGet || r.URL.Path != volumePath {
				return false
			}
			lists++
			replyError(w, http.StatusServiceUnavailable)
			return true
		}
	})
	if err := a.Volume(ctx, desired, rev); err != nil {
		t.Fatalf("unchanged volume required pool inventory: %v", err)
	}
	daemon.change(func(f *fixture) {
		if lists != 0 || f.changeCount != 1 {
			t.Fatalf("no-op listed the pool %d times or repeated a write", lists)
		}
	})
	description := "updated"
	desired.Spec.Incus.Description = &description
	if err := a.Volume(ctx, desired, rev); !errors.Is(err, ErrRead) {
		t.Fatalf("update without inventory returned %v", err)
	}
	daemon.change(func(f *fixture) {
		if lists == 0 || f.changeCount != 1 {
			t.Fatalf("missing inventory did not fence the update: lists=%d writes=%d", lists, f.changeCount)
		}
	})
}
