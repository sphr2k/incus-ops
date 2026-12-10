package engine

import (
	"context"

	"github.com/cosi-project/runtime/pkg/state"

	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
	"github.com/sphr2k/incus-ops/internal/reconcile"
)

func (q *workQueue) finalizeRetiredInstance(ctx context.Context, entry journal.Entry, rev journal.Revision) (bool, error) {
	key := entry.Key
	if key.Kind != manifest.InstanceKind || entry.Pending != nil || q.native == nil ||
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
	if _, err := q.st.Get(ctx, observation(key).Pointer()); !state.IsNotFoundError(err) {
		return false, err
	}
	if !q.native.ProveProjectInstanceAbsent(ctx, key.Name) {
		return false, nil
	}
	var ack policy.Ack
	if entry.Launch != nil {
		if q.launch == nil {
			return false, errBinding
		}
		prepared, err := q.store.PreparedPolicy(ctx, q.launch.epoch)
		if err != nil || prepared.Source != rev {
			return false, errBinding
		}
		ack, err = readBrokerAck(ctx, q.launch.rpc, prepared.Revision)
		if err != nil {
			return false, errBinding
		}
	}
	if err := guard(); err != nil {
		return false, err
	}
	return true, q.store.FinalizeAbsentInstance(ctx, entry, rev, ack, brokerAckMaxAge)
}
