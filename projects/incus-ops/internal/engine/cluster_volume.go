package engine

import (
	"context"
	"errors"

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

// reconcileClusterVolumeCreates reconciles accepted local volumes without
// changing existing volumes. A failure on one member is not a fallback.
func reconcileClusterVolumeCreates(ctx context.Context, native *incusapi.Client, store *journal.Journal, guard reconcile.Guard, rev journal.Revision, members []manifest.MemberEnrollment) error {
	if guard == nil {
		return reconcile.ErrGuard
	}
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
	index, err := manifest.NewEnrollmentIndex(members)
	if err != nil {
		return err
	}
	var failures []error
	for _, v := range set.StorageVolumes {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(failures, err)...)
		}
		if v.Spec.Placement == nil {
			return errSnapshotScope
		}
		key, err := index.LocalVolumeKey(manifest.Identity{Kind: manifest.StorageVolumeKind, Project: v.Metadata.Project, Pool: v.Spec.Pool, Name: v.Metadata.Name, Member: v.Spec.Placement.Member})
		if err != nil {
			return err
		}
		if err := guard(ctx, key, rev); err != nil {
			failures = append(failures, err)
			continue
		}
		planned, err := reconcile.PlanClusterVolume(ctx, native, store, key, v.Spec.Incus)
		if err == nil {
			switch planned.Action {
			case reconcile.PlanCreate:
				err = dispatchClusterVolumeCreate(ctx, native, store, guard, rev, key, members)
			case reconcile.PlanNoop:
			default:
				err = reconcile.ErrUnsupported
			}
		}
		if err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}
