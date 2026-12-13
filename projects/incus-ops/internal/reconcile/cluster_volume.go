package reconcile

import (
	"context"
	"errors"
	"net/http"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/ownership"
)

// PlanClusterVolume reads and plans a local volume using the enrollment in
// its durable key. It neither records an intent nor dispatches a mutation.
func PlanClusterVolume(ctx context.Context, native *incusapi.Client, store *journal.Journal, key manifest.Identity, spec manifest.StorageVolumeFields) (VolumePlan, error) {
	if native == nil || store == nil || key.Kind != manifest.StorageVolumeKind || key.Project != native.Project() {
		return VolumePlan{}, ErrGuard
	}
	memberID, err := uuid.Parse(key.Member)
	if err != nil {
		return VolumePlan{}, ErrGuard
	}
	member, ok := store.EnrolledMember(memberID)
	if !ok {
		return VolumePlan{}, ErrGuard
	}
	entry, err := store.Get(ctx, key)
	if err != nil {
		return VolumePlan{}, err
	}
	if entry.Pending != nil {
		return VolumePlan{}, ErrRecovery
	}
	if err := native.CheckVolumeProject(ctx); err != nil {
		return VolumePlan{}, errors.Join(ErrRead, err)
	}
	if _, err := native.VerifyMemberEnrollment(ctx, member.Name, member.ID); err != nil {
		return VolumePlan{}, errors.Join(ErrRead, err)
	}
	live, etag, err := native.GetMemberCustomVolume(ctx, member.Name, key.Pool, key.Name)
	if api.StatusErrorCheck(err, http.StatusNotFound) {
		if entry.Applied != nil {
			return VolumePlan{}, ErrRecovery
		}
		inventory, err := native.ListEnrolledMemberCustomVolumes(ctx, member.Name, member.ID, key.Pool)
		if err != nil {
			return VolumePlan{}, errors.Join(ErrRead, err)
		}
		for _, volume := range inventory {
			if volume.Name == key.Name {
				return VolumePlan{}, ErrRead
			}
		}
		return PlanVolume(nil, key.Name, spec, nil)
	}
	if err != nil || live == nil || !incusapi.ExactETag(etag) {
		return VolumePlan{}, errors.Join(ErrRead, err)
	}
	if _, err := native.VerifyMemberEnrollment(ctx, member.Name, member.ID); err != nil {
		return VolumePlan{}, errors.Join(ErrRead, err)
	}
	marker, err := journal.ReadMarker(live.Config)
	if err != nil || entry.Applied == nil || entry.Applied.Retained || marker != entry.Applied.Marker ||
		!matchesVolumeTime(entry.Applied, resourceState{volume: live}) {
		return VolumePlan{}, journal.ErrOwnership
	}
	inventory, err := native.ListEnrolledMemberCustomVolumes(ctx, member.Name, member.ID, key.Pool)
	if err != nil {
		return VolumePlan{}, errors.Join(ErrRead, err)
	}
	if err := checkVolumeClaims(inventory, key, live, marker); err != nil {
		return VolumePlan{}, err
	}
	return PlanVolume(live, key.Name, spec, appliedFields(entry))
}

// CreateClusterVolume applies a create-only plan. The caller supplies the
// source and observation guard and serializes reconciliation for this key.
func CreateClusterVolume(ctx context.Context, native *incusapi.Client, store *journal.Journal, guard Guard, rev journal.Revision, key manifest.Identity, spec manifest.StorageVolumeFields) error {
	if guard == nil {
		return ErrGuard
	}
	if err := guard(ctx, key, rev); err != nil {
		return err
	}
	plan, err := PlanClusterVolume(ctx, native, store, key, spec)
	if err != nil {
		return err
	}
	if plan.Action != PlanCreate {
		return ErrUnsupported
	}
	id, err := uuid.Parse(key.Member)
	if err != nil {
		return ErrGuard
	}
	member, ok := store.EnrolledMember(id)
	if !ok {
		return ErrGuard
	}
	writer, err := incusapi.NewClusterVolumeWriter(native)
	if err != nil {
		return err
	}
	desired, err := digest(spec)
	if err != nil {
		return err
	}
	raw, err := ownership.VolumeProjection(plan.Create.StorageVolumePut, plan.Fields)
	if err != nil {
		return err
	}
	intent, err := store.Prepare(ctx, journal.Request{Key: key, Revision: rev, Action: journal.Create, DesiredHash: desired, Postcondition: journal.Hash(raw), OwnedFields: plan.Fields, Lifecycle: journal.Persistent})
	if err != nil {
		return err
	}
	err = store.Submit(ctx, key, intent.ID, func(ctx context.Context, pending journal.Intent) (uuid.UUID, error) {
		if err := guard(ctx, key, rev); err != nil {
			return uuid.Nil, journal.ErrNotSubmitted
		}
		post := plan.Create
		post.Config = withMarker(post.Config, pending.Marker)
		err := writer.Create(ctx, member.Name, id, key.Pool, post)
		if errors.Is(err, incusapi.ErrNotDispatched) {
			return uuid.Nil, journal.ErrNotSubmitted
		}
		return uuid.Nil, err
	})
	if err != nil {
		return err
	}
	return RecoverClusterVolumeCreate(ctx, native, store, key)
}

// RecoverClusterVolumeCreate settles a submitted create using readback only.
func RecoverClusterVolumeCreate(ctx context.Context, native *incusapi.Client, store *journal.Journal, key manifest.Identity) error {
	if native == nil || store == nil || key.Kind != manifest.StorageVolumeKind || key.Project != native.Project() {
		return ErrGuard
	}
	id, err := uuid.Parse(key.Member)
	if err != nil {
		return ErrGuard
	}
	member, ok := store.EnrolledMember(id)
	if !ok {
		return ErrGuard
	}
	entry, err := store.Get(ctx, key)
	if err != nil || entry.Pending == nil {
		return err
	}
	pending := entry.Pending
	if pending.Action != journal.Create || pending.Operation != uuid.Nil {
		return ErrRecovery
	}
	switch pending.Phase {
	case journal.Submitting, journal.Submitted, journal.Uncertain, journal.Verified:
	default:
		return ErrRecovery
	}

	if _, err := native.VerifyMemberEnrollment(ctx, member.Name, id); err != nil {
		return errors.Join(ErrRecovery, err)
	}
	live, etag, err := native.GetMemberCustomVolume(ctx, member.Name, key.Pool, key.Name)
	if err != nil || live == nil || !incusapi.ExactETag(etag) {
		return errors.Join(ErrRecovery, err)
	}
	if _, err := native.VerifyMemberEnrollment(ctx, member.Name, id); err != nil {
		return errors.Join(ErrRecovery, err)
	}
	marker, err := journal.ReadMarker(live.Config)
	if err != nil {
		return ErrRecovery
	}
	observed, err := ownership.VolumeProjection(live.Writable(), pending.OwnedFields)
	if err != nil {
		return ErrRecovery
	}
	inventory, err := native.ListEnrolledMemberCustomVolumes(ctx, member.Name, id, key.Pool)
	if err != nil {
		return errors.Join(ErrRecovery, err)
	}
	if err := checkVolumeClaims(inventory, key, live, marker); err != nil {
		return err
	}
	if err := store.VerifyVolume(ctx, key, pending.ID, marker, journal.Hash(observed), volumeCreatedAt(live), id.String()); err != nil {
		return err
	}
	return store.Commit(ctx, key, pending.ID)
}
