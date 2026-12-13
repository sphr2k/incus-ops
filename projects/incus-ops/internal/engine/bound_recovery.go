package engine

import (
	"context"
	"errors"
	"net/http"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/policy"
	"github.com/sphr2k/incus-ops/internal/reconcile"
)

// recoverMissingBound retires the association before the ordinary held-create
// path can allocate a new resource ID. No root or custom volume is removed.
func (q *workQueue) recoverMissingBound(ctx context.Context, launcher *boundLauncher, n node, rev journal.Revision, entry journal.Entry) (bool, error) {
	member := n.memberID()
	if entry.Applied.Member != member || (entry.Pending != nil && entry.Pending.Member != member) {
		return false, journal.ErrOwnership
	}
	native, err := q.writerOn(ctx, member)
	if err != nil || native == nil || native.Project() != n.key.Project {
		return false, errors.Join(reconcile.ErrGuard, err)
	}
	instance, _, err := native.GetInstance(ctx, n.key.Name)
	if err == nil && instance != nil {
		return false, nil
	}
	if instance != nil || !api.StatusErrorCheck(err, http.StatusNotFound) {
		return false, errors.Join(reconcile.ErrRead, err)
	}

	if q.clustered() {
		enrolled, placed := n.Member()
		if !placed {
			return false, errMemberRejected
		}
		native, err = q.members.cluster.ForMember(ctx, enrolled.Name)
		if err != nil {
			return false, memberError(err)
		}
	}

	guard := func(ctx context.Context) error {
		if err := q.stageGuard(ctx, n.key, rev); err != nil {
			return err
		}
		source, err := readSource(ctx, q.st)
		if err != nil || !source.usable() || source.Revision != rev || source.graph.inclusion.Protects(n.key) {
			return reconcile.ErrGuard
		}
		current := source.graph.nodes[nativeID(n.key)]
		if current.memberID() != member || current.binding == nil || current.binding.Provider != policy.Doppler {
			return reconcile.ErrGuard
		}
		if q.clustered() {
			enrolled, placed := current.Member()
			if !placed {
				return errMemberRejected
			}
			writer, err := q.members.cluster.ForMember(ctx, enrolled.Name)
			if err != nil {
				return memberError(err)
			}
			if writer != native {
				return errMemberUnavailable
			}
		}
		return nil
	}
	if err := guard(ctx); err != nil {
		return false, err
	}
	if !missingBoundQuiescent(ctx, native, entry.Pending) {
		return false, reconcile.ErrRecovery
	}
	absent := func(ctx context.Context) bool {
		applied := entry.Applied
		if !native.ProveProjectInstanceIdentityAbsent(ctx, n.key.Name, applied.NativeUUID, applied.Marker.Resource.String()) {
			return false
		}
		pending := entry.Pending
		return pending == nil || pending.NativeUUID == "" || pending.NativeUUID == applied.NativeUUID ||
			native.ProveProjectInstanceIdentityAbsent(ctx, n.key.Name, pending.NativeUUID, pending.Marker.Resource.String())
	}
	if !absent(ctx) {
		// The identity path can repair a stopped, uniquely identified rename
		// when there is no pending operation. It never submits a create.
		if entry.Pending == nil && native.ProveProjectInstanceAbsent(ctx, n.key.Name) {
			applier, err := q.launchApplier(ctx, launcher, member, q.stageGuard)
			if err != nil {
				return false, err
			}
			return false, applier.RestoreInstanceName(ctx, n.key, rev)
		}
		return false, journal.ErrOwnership
	}

	prepared, err := launcher.policy(ctx, q.store)
	if err != nil || prepared.Source != rev {
		return false, errBinding
	}
	ack, err := readBrokerAck(ctx, launcher.rpc, prepared.Revision)
	if err != nil {
		return false, errBinding
	}
	if err := guard(ctx); err != nil {
		return false, err
	}
	// Recheck after the RPC, which may have waited while native state changed.
	if !missingBoundQuiescent(ctx, native, entry.Pending) || !absent(ctx) {
		return false, reconcile.ErrRecovery
	}
	if err := guard(ctx); err != nil {
		return false, err
	}
	if err := q.store.ResetMissingBoundInstance(ctx, entry, rev, ack, brokerAckMaxAge); err != nil {
		if errors.Is(err, journal.ErrPending) {
			return false, errBinding
		}
		return false, err
	}
	return true, nil
}

func missingBoundQuiescent(ctx context.Context, native *incusapi.Writer, pending *journal.Intent) bool {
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
