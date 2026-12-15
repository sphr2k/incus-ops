package journal

import (
	"context"
	"strings"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

// PruneTarget is a legacy removal authorization derived from a previous Git
// snapshot. Pruning now follows the deletion policy observed on the incarnation
// (ADR-043). Only cluster migration still reads it to report dropped entries.
type PruneTarget struct {
	Key        manifest.Identity
	Resource   uuid.UUID
	NativeUUID string
}

func instanceKey(instance manifest.Instance) manifest.Identity {
	return manifest.Identity{Kind: manifest.InstanceKind, Project: instance.Metadata.Project, Name: instance.Metadata.Name}
}

// CommitPruned removes ownership after the caller verifies native absence.
// The request must have matched the recorded incarnation at admission.
func (j *Journal) CommitPruned(ctx context.Context, key manifest.Identity, rev Revision, marker Marker) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.ready(ctx); err != nil {
		return err
	}
	if err := j.checkActive(ctx, rev); err != nil {
		return err
	}
	h, err := j.readHeader(ctx)
	if err != nil {
		return err
	}
	granted, err := h.grantsKey(key)
	if err != nil {
		return err
	}
	if granted {
		return ErrPending
	}
	entry, err := j.readEntry(ctx, key)
	if err != nil {
		return err
	}
	if entry.Applied == nil || entry.Applied.Marker != marker || !deletableClass(key, entry.Applied.Lifecycle) {
		return ErrOwnership
	}
	return j.destroyEntry(ctx, key)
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
	set, err := manifest.DecodeSnapshot(h.Snapshot)
	if err != nil {
		return err
	}
	for _, instance := range set.Instances {
		if instanceKey(instance) != key || instance.APIVersion != manifest.LifecycleVersion || Lifecycle(strings.ToLower(instance.Spec.RootLifecycle)) != class {
			continue
		}
		return j.editEntry(ctx, key, func(entry *Entry) error {
			if entry.Applied == nil || !live.Present || live.Marker != entry.Applied.Marker ||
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
