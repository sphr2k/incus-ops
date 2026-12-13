package engine

import (
	"context"

	"github.com/cosi-project/runtime/pkg/state"

	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
	"github.com/sphr2k/incus-ops/internal/reconcile"
)

// retiredObservationAbsent reports whether the observer has no record of a
// retired instance on the member its operation was pinned to. Without a known
// member in cluster mode the observation cannot prove absence.
func (q *workQueue) retiredObservationAbsent(ctx context.Context, g *graph, entry journal.Entry) (bool, error) {
	target, known := g.observationOf(entry.Key, func() string { return recordedMember(entry) })
	if !known {
		return false, nil
	}
	if _, err := q.st.Get(ctx, target.Pointer()); !state.IsNotFoundError(err) {
		return false, err
	}
	return true, nil
}

func (q *workQueue) finalizeRetiredInstance(ctx context.Context, entry journal.Entry, rev journal.Revision) (bool, error) {
	key := entry.Key
	if key.Kind != manifest.InstanceKind || entry.Pending != nil || (q.native == nil && !q.clustered()) ||
		(entry.Applied != nil && entry.Applied.Revision.Generation >= rev.Generation) {
		return false, nil
	}
	guard := func() error {
		if err := q.retainGuard(ctx, key, rev); err != nil {
			return err
		}
		active, err := readSource(ctx, q.st)
		if err != nil || !active.Fresh || active.Revision != rev || active.graph == nil ||
			(&orphanEvidence{source: active}).activeInstance(key) {
			return reconcile.ErrGuard
		}
		return nil
	}
	if err := guard(); err != nil {
		return false, err
	}
	active, err := readSource(ctx, q.st)
	if err != nil || active.graph == nil {
		return false, reconcile.ErrGuard
	}
	if absent, err := q.retiredObservationAbsent(ctx, active.graph, entry); !absent {
		return false, err
	}
	// The proof reads through the member the instance was pinned to.
	native, err := q.writerOn(ctx, entryMember(entry))
	if err != nil {
		return false, err
	}
	if applied := entry.Applied; applied != nil {
		if !native.ProveProjectInstanceIdentityAbsent(ctx, key.Name, applied.NativeUUID, applied.Marker.Resource.String()) {
			return false, nil
		}
	} else if !native.ProveProjectInstanceAbsent(ctx, key.Name) {
		return false, nil
	}
	var ack policy.Ack
	if entry.Launch != nil {
		// Only the broker of the instance's own member proves revocation.
		launch, err := q.launcherFor(entryMember(entry))
		if err != nil {
			return false, err
		}
		if launch == nil {
			return false, errBinding
		}
		prepared, err := launch.policy(ctx, q.store)
		if err != nil || prepared.Source != rev {
			return false, errBinding
		}
		ack, err = readBrokerAck(ctx, launch.rpc, prepared.Revision)
		if err != nil {
			return false, errBinding
		}
	}
	if err := guard(); err != nil {
		return false, err
	}
	return true, q.store.FinalizeAbsentInstance(ctx, entry, rev, ack, brokerAckMaxAge)
}
