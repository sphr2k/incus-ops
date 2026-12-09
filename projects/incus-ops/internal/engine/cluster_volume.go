package engine

import (
	"context"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/reconcile"
)

// dispatchClusterVolumeCreate uses the accepted snapshot, not an externally
// supplied payload. The caller must serialize work per key and supply a guard
// for freshness and dependency readiness. This path does not update volumes.
func dispatchClusterVolumeCreate(ctx context.Context, native *incusapi.Client, store *journal.Journal, guard reconcile.Guard, rev journal.Revision, key manifest.Identity, members []manifest.MemberEnrollment) error {
	active, raw, err := store.ActiveSnapshot(ctx)
	if err != nil {
		return err
	}
	if active != rev {
		return journal.ErrStale
	}
	set, err := store.DecodeSnapshot(raw)
	if err != nil {
		return err
	}
	graph, err := resolveClusterPlacement(set, members)
	if err != nil {
		return err
	}
	member, ok := graph.volumes[key]
	if !ok {
		return errSnapshotScope
	}
	persisted, ok := store.EnrolledMember(member.ID)
	if !ok || persisted != member {
		return errSnapshotScope
	}
	for _, volume := range set.StorageVolumes {
		if volume.Metadata.Project == key.Project && volume.Metadata.Name == key.Name && volume.Spec.Pool == key.Pool && volume.Spec.Placement.Member == member.Name {
			return reconcile.CreateClusterVolume(ctx, native, store, guard, rev, key, volume.Spec.Incus)
		}
	}
	return errSnapshotScope
}
