package engine

import (
	"context"

	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/observer"
	"github.com/sphr2k/incus-ops/internal/reconcile"
)

func (q *workQueue) instanceCoverage(ctx context.Context) bool {
	for id := range q.members.members {
		if !q.covered(ctx, observer.Scope{Kind: observer.InstanceType, Project: q.project, Member: id}) {
			return false
		}
	}
	return true
}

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
	pools, memberID := q.filePools, ""
	if q.clustered() {
		entry, err := q.store.Get(ctx, key)
		if err != nil || entry.Applied == nil {
			return reconcile.ErrGuard
		}
		memberID = entry.Applied.Member
		member, enrolled := q.members.members[memberID]
		if !enrolled {
			return reconcile.ErrGuard
		}
		pools = q.members.pools[member.Name]
		if !q.instanceCoverage(ctx) {
			return reconcile.ErrGuard
		}
	}
	for _, pool := range pools {
		if !q.covered(ctx, observer.Scope{Kind: observer.VolumeType, Project: q.project, Pool: pool, Member: memberID}) {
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
	memberID := entryMember(entry)
	pruner, err := q.on(ctx, q.pruner, memberID)
	if err != nil {
		return true, err
	}
	var pools []string
	if q.clustered() {
		pools = q.members.pools[q.members.members[memberID].Name]
	}
	return true, pruner.Prune(ctx, target, rev, retained, func() error {
		current, err := q.store.Get(ctx, entry.Key)
		if err != nil {
			return err
		}
		handled, err := q.revokeBound(ctx, entry.Key, rev, false)
		if err == nil && current.Launch != nil && !handled {
			return errBinding
		}
		return err
	}, pools...)
}
