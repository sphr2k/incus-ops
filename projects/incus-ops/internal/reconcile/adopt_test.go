package reconcile

import (
	"errors"
	"testing"
	"time"

	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
)

func TestAdoptRunningVMMarksOnlyApprovedIncarnation(t *testing.T) {
	a, native, store, rev, _ := testApplier(t)
	ctx := t.Context()
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	native.change(func(f *fixture) {
		f.workload = &api.Instance{
			Name: name, Project: project, Type: string(api.InstanceTypeVM), StatusCode: api.Running, CreatedAt: created,
			InstancePut: api.InstancePut{Config: api.ConfigMap{"limits.cpu": "2", "user.foreign": "preserve"}},
		}
	})
	desired := desiredInstance()
	desired.Spec.Incus.Type, desired.Spec.Incus.Source = api.InstanceTypeVM, nil
	target := Adoption{Key: instanceKey, Instance: &desired}
	before, err := a.Adopt(ctx, target, rev, nil)
	if !errors.Is(err, ErrAdoptionApproval) || before == "" {
		t.Fatalf("read-only plan returned %q, %v", before, err)
	}
	native.change(func(f *fixture) {
		f.workload.CreatedAt = created.Add(time.Minute)
	})
	after, err := a.Adopt(ctx, target, rev, []journal.Digest{before})
	if !errors.Is(err, ErrAdoptionApproval) || after == "" || after == before {
		t.Fatalf("replacement with the same ETag accepted an earlier approval: %q, %v", after, err)
	}
	native.change(func(f *fixture) {
		if f.changeCount != 0 {
			t.Fatal("review or stale approval reached Incus")
		}
	})
	for range 2 {
		if _, err := a.Adopt(ctx, target, rev, []journal.Digest{after}); err != nil {
			t.Fatal(err)
		}
	}
	entry, err := store.Get(ctx, instanceKey)
	if err != nil || entry.Pending != nil || entry.Applied == nil ||
		len(entry.Applied.OwnedFields) != 1 || entry.Applied.OwnedFields[0].Name != "limits.cpu" {
		t.Fatalf("ownership baseline missing after adoption: %v", err)
	}
	native.change(func(f *fixture) {
		marker, err := journal.ReadMarker(f.workload.Config)
		if err != nil || marker != entry.Applied.Marker || f.changeCount != 1 || f.workload.StatusCode != api.Running ||
			f.workload.Config["limits.cpu"] != "2" || f.workload.Config["user.foreign"] != "preserve" {
			t.Fatal("adoption changed the workload beyond its ownership marker")
		}
	})
}

func TestAdoptVolumePreservesNativeDescriptionAndConfig(t *testing.T) {
	a, native, _, rev, _ := testApplier(t)
	ctx := t.Context()
	native.change(func(f *fixture) {
		f.volume = &api.StorageVolume{
			Name: volumeName, Project: project, Type: "custom", ContentType: "filesystem", CreatedAt: time.Now(),
			StorageVolumePut: api.StorageVolumePut{Config: api.ConfigMap{"size": "1GiB", "user.foreign": "preserve"}, Description: "external"},
		}
	})
	desired := manifest.StorageVolume{Spec: manifest.StorageVolumeSpec{Pool: pool,
		Incus: manifest.StorageVolumeFields{ContentType: "filesystem"}}}
	target := Adoption{Key: volumeKey, Volume: &desired}
	approval, err := a.Adopt(ctx, target, rev, nil)
	if !errors.Is(err, ErrAdoptionApproval) || approval == "" {
		t.Fatalf("volume review returned %q, %v", approval, err)
	}
	native.change(func(f *fixture) { f.volume.Description = "changed separately" })
	revised, err := a.Adopt(ctx, target, rev, []journal.Digest{approval})
	if !errors.Is(err, ErrAdoptionApproval) || revised == "" || revised == approval {
		t.Fatalf("volume edit without ETag change accepted an earlier approval: %q, %v", revised, err)
	}
	if _, err := a.Adopt(ctx, target, rev, []journal.Digest{revised}); err != nil {
		t.Fatal(err)
	}
	native.change(func(f *fixture) {
		if f.changeCount != 1 || f.volume.Description != "changed separately" ||
			f.volume.Config["size"] != "1GiB" || f.volume.Config["user.foreign"] != "preserve" {
			t.Fatal("adopting the volume overwrote native data configuration")
		}
	})
}
