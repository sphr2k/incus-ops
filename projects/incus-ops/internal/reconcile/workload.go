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

// WorkloadQuiescent checks both project-wide and member-specific evidence.
// A known active operation rules out recovery even if the list omits it.
func WorkloadQuiescent(ctx context.Context, native *incusapi.Writer, pending *journal.Intent) bool {
	if !native.NoActiveProjectOperations(ctx) {
		return false
	}
	if pending == nil || pending.Operation == uuid.Nil {
		return true
	}
	op, err := native.Operation(ctx, pending.Operation)
	return (op == nil && api.StatusErrorCheck(err, http.StatusNotFound)) ||
		(err == nil && op != nil && op.ID == pending.Operation.String() && incusapi.TerminalOperationStatus(op.StatusCode))
}

// RecoverDeclaredWorkload lets the bound reconciler settle an interrupted
// dispatch before it prepares the current grant. This submits no native write.
func (a *Applier) RecoverDeclaredWorkload(ctx context.Context, key manifest.Identity, rev journal.Revision) (journal.Entry, error) {
	entry, _, err := a.workloadRead(ctx, key, rev)
	return entry, err
}

// workloadRead settles evidence for a previous dispatch, then hands the
// current live object to the same planner used when there was no interruption.
func (a *Applier) workloadRead(ctx context.Context, key manifest.Identity, rev journal.Revision) (journal.Entry, resourceState, error) {
	entry, live, err := a.entryAndRead(ctx, key, rev)
	if !errors.Is(err, ErrRecovery) && !errors.Is(err, ErrOperation) && !errors.Is(err, journal.ErrOwnership) {
		return entry, live, err
	}
	entry, readErr := a.journal.Get(ctx, key)
	if readErr != nil {
		return entry, resourceState{}, readErr
	}
	if entry.Pending != nil && entry.Pending.Member != a.memberID() ||
		entry.Applied != nil && entry.Applied.Member != a.memberID() {
		return entry, resourceState{}, err
	}
	if entry.Pending == nil && entry.Applied == nil {
		return entry, resourceState{}, err
	}
	live, readErr = a.read(ctx, key)
	if readErr != nil {
		return entry, resourceState{}, err
	}
	if !canReplanWorkload(entry, live) {
		return entry, live, err
	}
	if !WorkloadQuiescent(ctx, a.native, entry.Pending) {
		return entry, live, err
	}
	// Recheck after the operation barrier. An earlier request could have
	// completed between the initial read and the operation inventory.
	latest, readErr := a.read(ctx, key)
	if readErr != nil || latest.live() != live.live() || !canReplanWorkload(entry, latest) {
		return entry, latest, err
	}
	if !latest.present() {
		if entry.Launch != nil || !a.workloadIdentityAbsent(ctx, key, entry) {
			return entry, latest, err
		}
	}
	if err := a.authorize(ctx, key, rev); err != nil {
		return entry, latest, err
	}
	var observed journal.Digest
	if partialWorkloadUpdate(entry, latest) {
		if latest.volume != nil {
			if err := a.checkVolumeInventory(ctx, key, latest); err != nil {
				return entry, latest, err
			}
		}
		fields := ownership.ProjectionFields(appliedFields(entry), entry.Pending.OwnedFields)
		observed, readErr = latest.project(fields, journal.Update)
		if readErr != nil {
			return entry, latest, readErr
		}
	}
	if err := a.journal.ReplanWorkload(ctx, entry, rev, !latest.present(), observed, observedRebuildRoot(entry, latest)); err != nil {
		return entry, latest, err
	}
	entry, err = a.journal.Get(ctx, key)
	return entry, latest, err
}

func canReplanWorkload(entry journal.Entry, live resourceState) bool {
	return !live.present() || unchangedWorkloadEffect(entry, live) ||
		partialWorkloadUpdate(entry, live) || observedRebuildRoot(entry, live) != ""
}

func unchangedWorkloadEffect(entry journal.Entry, live resourceState) bool {
	pending := entry.Pending
	if pending == nil || pending.Before != live.live().Fingerprint ||
		pending.NativeUUID != live.nativeUUID() || pending.VolumeCreatedAt != volumeCreatedAt(live.volume) {
		return false
	}
	if pending.Action == journal.Adopt {
		return entry.Applied == nil && live.marker == (journal.Marker{})
	}
	if entry.Applied == nil || live.marker != entry.Applied.Marker {
		return false
	}
	switch pending.Action {
	case journal.Update:
		return true
	case journal.Power:
		// Older intents encode only the target power in the postcondition.
		if live.instance == nil || live.instance.Ephemeral {
			return false
		}
		var opposite api.StatusCode
		switch live.instance.StatusCode {
		case api.Stopped:
			opposite = api.Running
		case api.Running:
			opposite = api.Stopped
		default:
			return false
		}
		fields := ownership.ProjectionFields(appliedFields(entry), pending.OwnedFields)
		projected, err := powerProjection(live.instance, fields, opposite)
		return err == nil && projected == pending.Postcondition
	default:
		return false
	}
}

func (a *Applier) workloadIdentityAbsent(ctx context.Context, key manifest.Identity, entry journal.Entry) bool {
	tracking := ""
	incarnation := ""
	if entry.Applied != nil {
		tracking = entry.Applied.Marker.Resource.String()
		incarnation = entry.Applied.NativeUUID
	} else if entry.Pending != nil {
		tracking = entry.Pending.Marker.Resource.String()
		incarnation = entry.Pending.NativeUUID
	}
	switch key.Kind {
	case manifest.InstanceKind:
		return a.native.ProveProjectInstanceIdentityAbsent(ctx, key.Name, incarnation, tracking)
	case manifest.StorageVolumeKind:
		items, err := a.native.ListLocalCustomVolumes(ctx, key.Pool, a.member.ID)
		if err != nil {
			return false
		}
		for _, item := range items {
			if item.Name == "" || item.Type != "custom" || (item.Project != "" && item.Project != key.Project) ||
				item.Name == key.Name || item.Config["user.incus-ops.resource-id"] == tracking {
				return false
			}
		}
		return true
	default:
		return false
	}
}

// The new marker proves an update reached this incarnation. Keep both sets of
// owned fields until the current configuration has been checked and repaired.
func partialWorkloadUpdate(entry journal.Entry, live resourceState) bool {
	pending := entry.Pending
	return live.present() && pending != nil && pending.Action == journal.Update &&
		!pending.RevokeBinding && !pending.OCIConfigRepair && entry.Applied != nil && entry.Launch == nil &&
		pending.Marker == live.marker && matchesVolumeTime(entry.Applied, live) &&
		((pending.NativeUUID != "" && pending.NativeUUID == live.nativeUUID() && pending.NativeUUID == entry.Applied.NativeUUID) ||
			(pending.VolumeCreatedAt != "" && pending.VolumeCreatedAt == volumeCreatedAt(live.volume)))
}
