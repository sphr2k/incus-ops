package engine

import (
	"context"

	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/observer"
	"github.com/sphr2k/incus-ops/internal/reconcile"
)

func (q *workQueue) pruneGuard(ctx context.Context, key manifest.Identity, rev journal.Revision) error {
	if err := q.retainGuard(ctx, key, rev); err != nil {
		return err
	}
	active, err := readSource(ctx, q.st)
	if err != nil || !active.Fresh || active.Revision != rev || active.graph == nil ||
		(&orphanEvidence{project: q.project, source: active}).activeInstance(key) {
		return reconcile.ErrGuard
	}
	if _, allowed, err := q.store.PruneTarget(ctx, rev, key); err != nil || !allowed {
		return reconcile.ErrGuard
	}
	for _, pool := range q.filePools {
		if !q.covered(ctx, observer.Scope{Kind: observer.VolumeType, Project: q.project, Pool: pool}) {
			return reconcile.ErrGuard
		}
	}
	return nil
}

func (q *workQueue) prune(ctx context.Context, entry journal.Entry, rev journal.Revision) (bool, error) {
	if entry.Pending != nil && entry.Pending.Action == journal.Delete {
		phase := entry.Pending.Phase
		retainer, err := q.on(ctx, q.retainer, entryMember(entry))
		if err != nil {
			return true, err
		}
		recovered, err := retainer.Recover(ctx, entry.Key, rev)
		if phase != journal.Prepared || err != nil {
			return true, err
		}
		// Prepared intents have not crossed the submission boundary.
		entry = recovered
	}
	if q.pruner == nil || entry.Key.Kind != manifest.InstanceKind {
		return false, nil
	}
	target, allowed, err := q.store.PruneTarget(ctx, rev, entry.Key)
	if err != nil || !allowed {
		return false, err
	}
	if err := q.pruneGuard(ctx, entry.Key, rev); err != nil {
		return true, err
	}
	active, err := readSource(ctx, q.st)
	if err != nil || !active.Fresh || active.Revision != rev || active.graph == nil {
		return true, reconcile.ErrGuard
	}
	retained := make(map[manifest.Identity]bool)
	for _, node := range active.graph.nodes {
		if node.volume != nil {
			retained[node.key] = true
		}
	}
	// A separately declared custom volume survives deletion of its
	// consumer, even when both declarations disappeared in this revision.
	entries, err := q.store.List(ctx)
	if err != nil {
		return true, err
	}
	for _, owned := range entries {
		if owned.Key.Kind == manifest.StorageVolumeKind && owned.Applied != nil {
			retained[owned.Key] = true
		}
	}
	pruner, err := q.on(ctx, q.pruner, entryMember(entry))
	if err != nil {
		return true, err
	}
	return true, pruner.Prune(ctx, target, rev, retained, func() error {
		if entry.Launch != nil {
			launch, err := q.launcherFor(entryMember(entry))
			if err != nil {
				return err
			}
			if launch == nil {
				return errBinding
			}
		}
		_, err := q.revokeBound(ctx, entry.Key, rev, false)
		return err
	})
}
