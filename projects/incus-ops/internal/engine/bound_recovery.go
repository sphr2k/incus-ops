package engine

import (
	"context"
	"errors"
	"net/http"

	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/policy"
	"github.com/sphr2k/incus-ops/internal/reconcile"
)

// recoverMissingBound retires the association before the ordinary held-create
// path can allocate a new resource ID. No root or custom volume is removed.
func (q *workQueue) recoverMissingBound(ctx context.Context, launcher *boundLauncher, n node, rev journal.Revision, entry journal.Entry) (bool, error) {
	member := n.memberID()
	if entry.Applied.Member != member {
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
	if !reconcile.WorkloadQuiescent(ctx, native) {
		return false, reconcile.ErrGuard
	}
	absent := func(ctx context.Context) bool {
		applied := entry.Applied
		return native.ProveProjectInstanceIdentityAbsent(ctx, n.key.Name, applied.NativeUUID, applied.Marker.Resource.String())
	}
	if !absent(ctx) {
		// The identity path can repair a stopped, uniquely identified rename
		// before a create can be considered.
		if native.ProveProjectInstanceAbsent(ctx, n.key.Name) {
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
		return false, &bindingError{
			reason:   "policy_not_prepared",
			detail:   formatBindingContext(n, member, "recovery waiting on prepared policy for active revision"),
			nextStep: "Wait for the policy controller to prepare the policy bundle.",
		}
	}
	ack, err := readBrokerAck(ctx, launcher.rpc, prepared.Revision)
	if err != nil {
		return false, &bindingError{
			reason:   "broker_ack_missing",
			detail:   formatBindingContext(n, member, "recovery waiting on broker policy acknowledgement"),
			nextStep: "Wait for the broker to acknowledge the policy.",
		}
	}
	if err := guard(ctx); err != nil {
		return false, err
	}
	// Recheck after the RPC, which may have waited while native state changed.
	if !reconcile.WorkloadQuiescent(ctx, native) || !absent(ctx) {
		return false, reconcile.ErrGuard
	}
	if err := guard(ctx); err != nil {
		return false, err
	}
	if err := q.store.ResetMissingBoundInstance(ctx, entry, rev, ack, brokerAckMaxAge); err != nil {
		if errors.Is(err, journal.ErrPending) {
			return false, &bindingError{
				reason:   "bound_recovery_pending",
				detail:   formatBindingContext(n, member, "waiting on broker ACK freshness before resetting missing bound instance"),
				nextStep: "Wait for the broker ACK to refresh.",
			}
		}
		return false, err
	}
	return true, nil
}
