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
	if err != nil || entry.Applied == nil || entry.Applied.Retained || marker != entry.Applied.Marker {
		return VolumePlan{}, journal.ErrOwnership
	}
	return PlanVolume(live, key.Name, spec, appliedFields(entry))
}
