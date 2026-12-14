package journal

import (
	"testing"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

// A removal may name only the incarnation it recorded: an instance by its
// native UUID, a custom volume by its creation time, and only in the lifecycle
// class that the kind permits.
func TestDeletionAdmissionNeedsRecordedIncarnation(t *testing.T) {
	instance := manifest.Identity{Kind: manifest.InstanceKind, Project: "lab", Name: "app"}
	volume := manifest.Identity{Kind: manifest.StorageVolumeKind, Project: "lab", Pool: "local", Name: "data"}
	native := uuid.NewString()
	const created = "2026-12-14T10:00:00Z"
	cases := []struct {
		name    string
		key     manifest.Identity
		applied Applied
		live    Live
		want    bool
	}{
		{"instance with recorded native UUID", instance, Applied{Lifecycle: Disposable, NativeUUID: native}, Live{NativeUUID: native}, true},
		{"instance replaced under its name", instance, Applied{Lifecycle: Disposable, NativeUUID: native}, Live{NativeUUID: uuid.NewString()}, false},
		{"instance in the persistent class", instance, Applied{Lifecycle: Persistent, NativeUUID: native}, Live{NativeUUID: native}, false},
		{"volume with recorded creation time", volume, Applied{Lifecycle: Persistent, VolumeCreatedAt: created}, Live{VolumeCreatedAt: created}, true},
		{"volume without recorded creation time", volume, Applied{Lifecycle: Persistent}, Live{}, false},
		{"volume replaced under its name", volume, Applied{Lifecycle: Persistent, VolumeCreatedAt: created}, Live{VolumeCreatedAt: "2026-12-14T11:00:00Z"}, false},
		{"volume in the disposable class", volume, Applied{Lifecycle: Disposable, VolumeCreatedAt: created}, Live{VolumeCreatedAt: created}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := deletableIncarnation(tc.key, &tc.applied, tc.live); got != tc.want {
				t.Fatalf("deletableIncarnation = %t, want %t", got, tc.want)
			}
		})
	}
}
