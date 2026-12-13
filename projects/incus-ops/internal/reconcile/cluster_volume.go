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
	req := journal.Request{Key: key, Revision: rev, Action: journal.Create, DesiredHash: desired, Postcondition: journal.Hash(raw), OwnedFields: plan.Fields, Lifecycle: journal.Persistent}
	want, err := store.NextMarker(ctx, req)
	if err != nil {
		return err
	}
	post := plan.Create
	post.Config = withMarker(post.Config, want)
	err = store.WithActiveRevision(ctx, rev, func() error {
		if err := guard(ctx, key, rev); err != nil {
			return err
		}
		return writer.Create(ctx, member.Name, id, key.Pool, post)
	})
	if err != nil && (errors.Is(err, incusapi.ErrNotDispatched) || !native.NoActiveProjectOperations(ctx)) {
		return err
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
	observed, err := ownership.VolumeProjection(live.Writable(), req.OwnedFields)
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
	if marker != want || journal.Hash(observed) != req.Postcondition {
		return ErrRecovery
	}
	return store.RecordObserved(ctx, req, marker, journal.Live{Present: true, Marker: marker, Member: key.Member, VolumeCreatedAt: volumeCreatedAt(live), Fingerprint: req.Postcondition})
}
