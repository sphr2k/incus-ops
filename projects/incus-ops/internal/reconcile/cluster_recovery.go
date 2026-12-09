package reconcile

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/ownership"
)

// RecoverClusterCreate settles an instance create by observing the original
// member. It cannot dispatch a replacement create. Other operation types
// intentionally remain unsupported by this recovery path.
func RecoverClusterCreate(ctx context.Context, native *incusapi.Client, store *journal.Journal, member manifest.MemberEnrollment, key manifest.Identity) error {
	if native == nil || store == nil || member.ID == uuid.Nil || key.Kind != manifest.InstanceKind || key.Project != native.Project() {
		return ErrGuard
	}
	entry, err := store.Get(ctx, key)
	if err != nil {
		return err
	}
	pending := entry.Pending
	if pending == nil {
		return nil
	}
	if pending.Action != journal.Create || pending.Member != member.ID.String() {
		return ErrRecovery
	}
	switch pending.Phase {
	case journal.Submitting, journal.Submitted, journal.Uncertain, journal.Verified:
	default:
		return ErrRecovery
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	if pending.Operation != uuid.Nil && pending.Phase != journal.Verified {
		op, err := native.WaitOperationOnMember(ctx, member.Name, member.ID, pending.Operation)
		if err != nil && !api.StatusErrorCheck(err, http.StatusNotFound) {
			return errors.Join(ErrRecovery, err)
		}
		if err == nil && op.StatusCode != api.Success {
			return ErrOperation
		}
	}
	instance, etag, err := native.GetEnrolledMemberInstance(ctx, member.Name, member.ID, key.Name)
	if err != nil || !incusapi.ExactETag(etag) || (instance.Project != "" && instance.Project != key.Project) {
		return errors.Join(ErrRecovery, err)
	}
	marker, err := journal.ReadMarker(instance.Config)
	if err != nil || marker != pending.Marker {
		return ErrRecovery
	}
	if pending.BaseImage != "" && instance.Config["volatile.base_image"] != string(pending.BaseImage) {
		return ErrRecovery
	}
	live := resourceState{instance: instance, etag: etag, marker: marker}
	actual, err := live.project(ownership.ProjectionFields(appliedFields(entry), pending.OwnedFields), pending.Action)
	if err != nil || actual != pending.Postcondition {
		return ErrRecovery
	}
	if err := store.VerifyNativeOnMember(ctx, key, pending.ID, marker, actual, live.nativeUUID(), member.ID.String()); err != nil {
		return err
	}
	return store.Commit(ctx, key, pending.ID)
}
