package journal

import (
	"context"
	"encoding/json"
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

func (j *Journal) updatePruneTargets(ctx context.Context, h *header, snapshot json.RawMessage) error {
	if len(snapshot) == 0 {
		h.PruneEnabled = false
		return nil
	}
	next, err := manifest.DecodeSnapshot(snapshot)
	if err != nil {
		return err
	}
	h.PruneEnabled = next.PruneEnabled() && !next.Inclusion.Unknown
	declared := make(map[manifest.Identity]bool, len(next.Instances))
	for _, instance := range next.Instances {
		declared[instanceKey(instance)] = true
	}

	// Do not revive an old removal authorization once the name is declared again.
	targets := make([]PruneTarget, 0, len(h.PruneTargets))
	for _, target := range h.PruneTargets {
		if !declared[target.Key] {
			targets = append(targets, target)
		}
	}
	if len(h.Snapshot) > 0 {
		previous, err := manifest.DecodeSnapshot(h.Snapshot)
		if err != nil {
			return err
		}
		for _, instance := range previous.Instances {
			key := instanceKey(instance)
			if declared[key] || instance.APIVersion != manifest.LifecycleVersion || instance.Spec.DeletionPolicy != "Delete" {
				continue
			}
			entry, err := j.readEntry(ctx, key)
			if err != nil {
				return err
			}
			if applied := entry.Applied; applied != nil && applied.NativeUUID != "" && applied.Lifecycle == Disposable {
				targets = append(targets, PruneTarget{key, applied.Marker.Resource, applied.NativeUUID})
			}
		}
	}
	h.PruneTargets = targets
	return nil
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
	target, exists := h.pruneTarget(key)
	return target, exists, nil
}

func (h *header) pruneTarget(key manifest.Identity) (PruneTarget, bool) {
	if h.PruneEnabled {
		for _, target := range h.PruneTargets {
			if target.Key == key {
				set, err := manifest.DecodeSnapshot(h.Snapshot)
				if err == nil && !set.Inclusion.Unknown && !set.Inclusion.Protects(key) {
					return target, true
				}
				break
			}
		}
	}
	return PruneTarget{}, false
}

// CommitPruned removes ownership after the caller verifies native absence.
// The active prune target must still identify the same disposable incarnation.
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
	target, authorized := h.pruneTarget(key)
	if !authorized {
		return ErrUnsafe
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
	if entry.Applied == nil || entry.Applied.Marker != marker ||
		entry.Applied.Lifecycle != Disposable || target.Resource != marker.Resource ||
		target.NativeUUID != entry.Applied.NativeUUID {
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
