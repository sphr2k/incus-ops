package reconcile

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
)

var ErrNameConflict = errors.New("declared Incus name is occupied by a different object")

// matchInstance identifies the original by its journaled UUID and full marker.
// A matching UUID with another marker, or the same UUID twice, is ambiguous.
// A different UUID carrying copied markers never becomes a rename candidate.
func matchInstance(inventory []api.Instance, applied journal.Applied) (string, error) {
	if applied.NativeUUID == "" {
		return "", journal.ErrOwnership
	}
	var candidate string
	for i := range inventory {
		item := &inventory[i]
		state := resourceState{instance: item}
		if state.nativeUUID() != applied.NativeUUID {
			continue
		}
		marker, err := journal.ReadMarker(item.Config)
		if err != nil || marker != applied.Marker || candidate != "" {
			return "", journal.ErrOwnership
		}
		candidate = item.Name
	}
	return candidate, nil
}

// readDeclaredInstance is used only by the desired-state instance writers.
// Retain, prune and recovery of pending operations never dispatch a rename.
// RestoreInstanceName repairs a declared instance's known identity without
// touching its workload configuration, power state, or broker policy.
func (a *Applier) RestoreInstanceName(ctx context.Context, key manifest.Identity, rev journal.Revision) error {
	if key.Kind != manifest.InstanceKind {
		return ErrGuard
	}
	_, _, err := a.readDeclaredInstance(ctx, key, rev)
	return err
}

func (a *Applier) readDeclaredInstance(ctx context.Context, key manifest.Identity, rev journal.Revision) (journal.Entry, resourceState, error) {
	entry, live, err := a.entryAndRead(ctx, key, rev)
	if !errors.Is(err, journal.ErrOwnership) || !a.options.AllowPower {
		return entry, live, err
	}
	entry, err = a.journal.Get(ctx, key)
	if err != nil {
		return entry, resourceState{}, err
	}
	if entry.Applied == nil || entry.Pending != nil || entry.Applied.Member != a.memberID() {
		return entry, resourceState{}, journal.ErrOwnership
	}
	inventory, err := a.native.ListIdentityInstances(ctx)
	if err != nil {
		return entry, resourceState{}, errors.Join(ErrRead, err)
	}
	from, err := matchInstance(inventory, *entry.Applied)
	if err != nil || from == "" || from == key.Name {
		return entry, resourceState{}, journal.ErrOwnership
	}
	for _, instance := range inventory {
		if instance.Name == key.Name {
			return entry, resourceState{}, ErrNameConflict
		}
	}
	original := key
	original.Name = from
	candidate, err := a.read(ctx, original)
	if err != nil || candidate.instance == nil || candidate.marker != entry.Applied.Marker ||
		candidate.nativeUUID() != entry.Applied.NativeUUID {
		return entry, resourceState{}, errors.Join(journal.ErrOwnership, err)
	}
	if err := a.authorize(ctx, key, rev); err != nil {
		return entry, resourceState{}, err
	}
	// Unrestricted backup import can reconstruct the same instance UUID,
	// creation time and user markers. Require Incus to strip imported UUIDs.
	if err := a.native.CheckRenameIdentityProject(ctx, candidate.instance.Type); err != nil {
		return entry, resourceState{}, errors.Join(journal.ErrOwnership, err)
	}
	id, err := a.native.RenameStoppedInstance(ctx, from, key.Name, candidate.etag, candidate.nativeUUID())
	if err != nil {
		return entry, resourceState{}, errors.Join(ErrRecovery, err)
	}
	if _, err := a.waitOperation(ctx, id); err != nil {
		return entry, resourceState{}, err
	}
	return a.entryAndRead(ctx, key, rev)
}

// checkCreateInventory requires successful scoped listing in addition to the
// direct 404 checked by execute. Coverage is supplied by the applier guard.
func (a *Applier) checkCreateInventory(ctx context.Context, key manifest.Identity) error {
	switch key.Kind {
	case manifest.InstanceKind:
		items, err := a.native.ListIdentityInstances(ctx)
		if err != nil {
			return errors.Join(ErrRead, err)
		}
		for _, item := range items {
			if item.Name == key.Name {
				return ErrNameConflict
			}
		}
	case manifest.StorageVolumeKind:
		items, err := a.native.ListLocalCustomVolumes(ctx, key.Pool, a.member.ID)
		if err != nil {
			return errors.Join(ErrRead, err)
		}
		for _, item := range items {
			if item.Name == "" || item.Type != "custom" || (item.Project != "" && item.Project != key.Project) {
				return ErrRead
			}
			if item.Name == key.Name {
				return ErrNameConflict
			}
		}
	}
	return nil
}

// checkVolumeClaims rejects multiple claims in the same project, pool and
// member. A timestamp can reject a replacement but cannot prove a rename.
func checkVolumeClaims(items []api.StorageVolume, key manifest.Identity, live *api.StorageVolume, marker journal.Marker) error {
	var found bool
	for _, item := range items {
		if item.Name == "" || item.Type != "custom" || (item.Project != "" && item.Project != key.Project) {
			return ErrRead
		}
		if item.Name == key.Name {
			observed, err := journal.ReadMarker(item.Config)
			if found || err != nil || observed != marker || !item.CreatedAt.Equal(live.CreatedAt) {
				return journal.ErrOwnership
			}
			found = true
		} else if tracking, err := uuid.Parse(item.Config["user.incus-ops.resource-id"]); err == nil &&
			tracking != uuid.Nil && tracking == marker.Resource {
			return journal.ErrOwnership
		}
	}
	if !found {
		return ErrRead
	}
	return nil
}

func (a *Applier) checkVolumeInventory(ctx context.Context, key manifest.Identity, live resourceState) error {
	items, err := a.native.ListLocalCustomVolumes(ctx, key.Pool, a.member.ID)
	if err != nil {
		return errors.Join(ErrRead, err)
	}
	return checkVolumeClaims(items, key, live.volume, live.marker)
}

func volumeCreatedAt(volume *api.StorageVolume) string {
	if volume == nil || volume.CreatedAt.IsZero() {
		return ""
	}
	return volume.CreatedAt.UTC().Format(time.RFC3339Nano)
}

// Marker equality and timestamp consistency are only meaningful at the
// previously accepted scoped name. Legacy entries lack a timestamp fence.
func matchesVolumeTime(applied *journal.Applied, state resourceState) bool {
	return state.volume == nil || applied == nil || applied.VolumeCreatedAt == "" ||
		applied.VolumeCreatedAt == volumeCreatedAt(state.volume)
}
