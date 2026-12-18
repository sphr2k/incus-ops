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
	for _, pool := range q.filePools {
		if !q.covered(ctx, observer.Scope{Kind: observer.VolumeType, Project: q.project, Pool: pool}) {
			return reconcile.ErrGuard
		}
	}
	return nil
}

// prune deletes a removed instance or custom volume only when the global prune
// switch is on and its observed incarnation carries the Delete policy last
// applied to it. It reports false when the caller should retain the object.
func (q *workQueue) prune(ctx context.Context, entry journal.Entry, rev journal.Revision) (bool, error) {
	if q.pruner == nil || (entry.Key.Kind != manifest.InstanceKind && entry.Key.Kind != manifest.StorageVolumeKind) {
		return false, nil
	}
	active, err := readSource(ctx, q.st)
	if err != nil || !active.Fresh || active.Revision != rev || active.graph == nil {
		return true, reconcile.ErrGuard
	}
	if !active.graph.prune {
		return false, nil
	}
	pruner, err := q.on(ctx, q.pruner, entryMember(entry))
	if err != nil {
		return true, err
	}
	deletable, err := pruner.Deletable(ctx, entry.Key, rev)
	if err != nil {
		return true, err
	}
	if !deletable {
		return false, nil
	}
	if err := q.pruneGuard(ctx, entry.Key, rev); err != nil {
		return true, err
	}
	if entry.Key.Kind == manifest.StorageVolumeKind {
		return true, pruner.PruneVolume(ctx, entry.Key, rev)
	}
	retained := make(map[manifest.Identity]bool)
	for _, node := range active.graph.nodes {
		if node.volume != nil {
			retained[node.key] = true
		}
	}
	return true, pruner.Prune(ctx, entry.Key, rev, retained, func() error {
		if entry.Launch != nil {
			launch, err := q.launcherFor(entryMember(entry))
			if err != nil {
				return err
			}
			if launch == nil {
				return &bindingError{
					reason:   "secret_binding_pending",
					detail:   formatMemberContext(entryMember(entry), "secret launcher not ready for volume pruning"),
					nextStep: "Wait for the secret broker launcher to initialize.",
				}
			}
		}
		_, err := q.revokeBound(ctx, entry.Key, rev, false)
		return err
	})
}
