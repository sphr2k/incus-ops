package reconcile

import (
	"errors"
	"testing"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

func TestVolumeInitialUIDGIDCreateAndImmutableOnUpdate(t *testing.T) {
	ctx := t.Context()
	applier, native, _, rev, _ := testApplier(t)

	cfg := map[string]string{
		"size":        "2GiB",
		"initial.uid": "1000",
		"initial.gid": "1000",
	}
	vol := manifest.StorageVolume{
		Metadata: manifest.Metadata{Name: volumeName, Project: project},
		Spec: manifest.StorageVolumeSpec{
			Pool:           pool,
			DeletionPolicy: "Retain",
			Incus: manifest.StorageVolumeFields{
				ContentType: "filesystem",
				Config:      &cfg,
			},
		},
	}

	// 1. Create passes initial.uid and initial.gid through to Incus.
	if err := applier.Volume(ctx, vol, rev); err != nil {
		t.Fatalf("create volume with initial.uid/gid failed: %v", err)
	}
	native.mu.Lock()
	createdUID := native.volume.Config["initial.uid"]
	createdGID := native.volume.Config["initial.gid"]
	native.mu.Unlock()
	if createdUID != "1000" || createdGID != "1000" {
		t.Fatalf("created volume missing initial.uid/gid: uid=%q gid=%q", createdUID, createdGID)
	}

	// 2. Growing size while keeping initial.uid/gid unchanged succeeds.
	growCfg := map[string]string{
		"size":        "4GiB",
		"initial.uid": "1000",
		"initial.gid": "1000",
	}
	vol.Spec.Incus.Config = &growCfg
	if err := applier.Volume(ctx, vol, rev); err != nil {
		t.Fatalf("grow volume with unchanged initial.uid/gid failed: %v", err)
	}

	// 3. Changing initial.uid or initial.gid on an existing volume is rejected with ErrUnsupported.
	changedUID := map[string]string{
		"size":        "4GiB",
		"initial.uid": "2000",
		"initial.gid": "1000",
	}
	vol.Spec.Incus.Config = &changedUID
	if err := applier.Volume(ctx, vol, rev); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("expected ErrUnsupported when changing initial.uid on existing volume, got %v", err)
	}

	changedGID := map[string]string{
		"size":        "4GiB",
		"initial.uid": "1000",
		"initial.gid": "2000",
	}
	vol.Spec.Incus.Config = &changedGID
	if err := applier.Volume(ctx, vol, rev); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("expected ErrUnsupported when changing initial.gid on existing volume, got %v", err)
	}
}
