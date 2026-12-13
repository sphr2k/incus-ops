package journal

import (
	"context"
	"strings"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

// PruneTarget binds a removed declaration to the exact previously owned incarnation.
type PruneTarget struct {
	Key        manifest.Identity
	Resource   uuid.UUID
	NativeUUID string
}

func instanceKey(instance manifest.Instance) manifest.Identity {
	return manifest.Identity{Kind: manifest.InstanceKind, Project: instance.Metadata.Project, Name: instance.Metadata.Name}
}

func (j *Journal) PruneTarget(ctx context.Context, revision Revision, key manifest.Identity) (PruneTarget, bool, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.ready(ctx); err != nil {
		return PruneTarget{}, false, err
	}
	h, err := j.readHeader(ctx)
	if err != nil {
		return PruneTarget{}, false, err
	}
	if h.Active != revision {
		return PruneTarget{}, false, ErrStale
	}
	entry, err := j.readEntry(ctx, key)
	if err != nil {
		return PruneTarget{}, false, err
	}
	target, allowed := j.pruneTarget(h, entry)
	return target, allowed, nil
}

// An earlier snapshot or retired name never supplies deletion authority.
func (j *Journal) pruneTarget(h *header, entry Entry) (PruneTarget, bool) {
	applied := entry.Applied
	key := entry.Key
	if applied == nil || applied.DeletionPolicy != "Delete" ||
		key.Kind != manifest.InstanceKind || manifest.ManagementName(key.Name) || applied.Lifecycle != Disposable ||
		!j.validOperationMember(key, applied.Member) || applied.NativeUUID == "" || applied.Marker.Resource == uuid.Nil {
		return PruneTarget{}, false
	}
	set, err := j.DecodeSnapshot(h.Snapshot)
	if err != nil || !set.PruneEnabled() || set.ProjectName() != key.Project || set.Inclusion.Unknown || set.Inclusion.Protects(key) {
		return PruneTarget{}, false
	}
	if j.enrollment != nil && set.IncusOps.Spec.Prune == nil {
		return PruneTarget{}, false
	}
	for _, instance := range set.Instances {
		if instanceKey(instance) == key {
			return PruneTarget{}, false
		}
	}
	return PruneTarget{key, applied.Marker.Resource, applied.NativeUUID}, true
}

func (j *Journal) declaredDeletionPolicy(h *header, key manifest.Identity, creating bool, prior string) string {
	set, err := j.DecodeSnapshot(h.Snapshot)
	if err != nil || set.Inclusion.Protects(key) {
		return ""
	}
	for _, instance := range set.Instances {
		if instanceKey(instance) != key {
			continue
		}
		if instance.Spec.DeletionPolicy == "Delete" &&
			(creating || instance.Spec.ExplicitlyDeletes() || prior == "Delete") {
			return "Delete"
		}
		return "Retain"
	}
	for _, volume := range set.StorageVolumes {
		if key.Kind == manifest.StorageVolumeKind && volume.Metadata.Project == key.Project &&
			volume.Metadata.Name == key.Name && volume.Spec.Pool == key.Pool &&
			(key.Member == "" && volume.Spec.Placement == nil ||
				volume.Spec.Placement != nil && j.enrollment[volume.Spec.Placement.Member].String() == key.Member) {
			if volume.Spec.DeletionPolicy == "Delete" &&
				(creating || volume.Spec.ExplicitlyDeletes() || prior == "Delete") {
				return "Delete"
			}
			return "Retain"
		}
	}
	return ""
}

// ApplyDeletionPolicy records the accepted declaration's policy after
// verifying the same native incarnation. Legacy instance defaults alone
// cannot grant Delete to an already existing object.
func (j *Journal) ApplyDeletionPolicy(ctx context.Context, key manifest.Identity, rev Revision, live Live) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.ready(ctx); err != nil {
		return err
	}
	h, err := j.readHeader(ctx)
	if err != nil {
		return err
	}
	if h.Active != rev {
		return ErrStale
	}
	return j.editEntry(ctx, key, func(entry *Entry) error {
		applied := entry.Applied
		if entry.Pending != nil || applied == nil || !live.Present || !live.Fingerprint.valid() || live.Marker != applied.Marker ||
			(key.Kind == manifest.InstanceKind && (applied.NativeUUID == "" || applied.NativeUUID != live.NativeUUID)) ||
			(key.Kind == manifest.StorageVolumeKind && (applied.VolumeCreatedAt == "" || applied.VolumeCreatedAt != live.VolumeCreatedAt)) {
			return ErrOwnership
		}
		policy := j.declaredDeletionPolicy(h, key, false, applied.DeletionPolicy)
		if policy != "" {
			applied.DeletionPolicy = policy
		}
		return nil
	})
}

// ReleaseUnappliedDelete keeps ownership when the caller has verified
// operation quiescence and the continued presence of the exact original.
func (j *Journal) ReleaseUnappliedDelete(ctx context.Context, key manifest.Identity, id uuid.UUID, live Live) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.inFlight[id] {
		return ErrPending
	}
	return j.editEntry(ctx, key, func(entry *Entry) error {
		pending, err := matchIntent(entry, id, Submitting, Submitted, Uncertain)
		if err != nil {
			return err
		}
		if pending.Action != Delete || entry.Applied == nil || !live.Present || live.NativeUUID == "" ||
			live.NativeUUID != pending.NativeUUID || live.Marker != pending.Marker || live.Fingerprint != pending.Before ||
			entry.Applied.NativeUUID != live.NativeUUID || entry.Applied.Marker != live.Marker {
			return ErrOwnership
		}
		entry.Pending = nil
		return nil
	})
}

// CommitPruned removes applied ownership only after the reconciler proves native
// absence and the operation is terminal. A later create gets a fresh marker.
func (j *Journal) CommitPruned(ctx context.Context, key manifest.Identity, id uuid.UUID) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.inFlight[id] {
		return ErrPending
	}
	return j.editEntry(ctx, key, func(entry *Entry) error {
		pending, err := matchIntent(entry, id, Submitting, Submitted, Uncertain)
		if err != nil {
			return err
		}
		if pending.Action != Delete || entry.Applied == nil ||
			entry.Applied.NativeUUID != pending.NativeUUID || entry.Applied.Marker != pending.Marker {
			return ErrOwnership
		}
		entry.Pending, entry.Applied, entry.Launch = nil, nil, nil
		entry.RebuildCleanup = RebuildCleanup{}
		recordPower(entry, false)
		return nil
	})
}

// AdoptLifecycle records an explicitly versioned policy for an existing
// incarnation. The accepted snapshot authorizes a metadata-only change.
func (j *Journal) AdoptLifecycle(ctx context.Context, key manifest.Identity, rev Revision, live Live, class Lifecycle) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	h, err := j.readHeader(ctx)
	if err != nil {
		return err
	}
	if h.Active != rev {
		return ErrStale
	}
	set, err := j.DecodeSnapshot(h.Snapshot)
	if err != nil {
		return err
	}
	for _, instance := range set.Instances {
		if instanceKey(instance) != key || instance.APIVersion != manifest.LifecycleVersion || Lifecycle(strings.ToLower(instance.Spec.RootLifecycle)) != class {
			continue
		}
		return j.editEntry(ctx, key, func(entry *Entry) error {
			if entry.Pending != nil || entry.Applied == nil || !live.Present || live.Marker != entry.Applied.Marker ||
				live.NativeUUID == "" || (entry.Applied.NativeUUID != "" && entry.Applied.NativeUUID != live.NativeUUID) {
				return ErrOwnership
			}
			entry.Applied.NativeUUID = live.NativeUUID
			entry.Applied.Lifecycle = class
			return nil
		})
	}
	return ErrUnsafe
}
