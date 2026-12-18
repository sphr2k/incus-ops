package engine

import (
	"context"
	"net/http"

	"github.com/cosi-project/runtime/pkg/state"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/reconcile"
)

// retiredObservationAbsent reports whether the observer has no record of a
// retired resource on its recorded member. Without a known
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

func (q *workQueue) finalizeRetired(ctx context.Context, entry journal.Entry, rev journal.Revision) (bool, error) {
	key := entry.Key
	if (q.native == nil && !q.clustered()) || entry.Applied == nil || entry.Applied.Revision.Generation >= rev.Generation ||
		(key.Kind != manifest.InstanceKind && key.Kind != manifest.StorageVolumeKind) {
		return false, nil
	}
	guard := func() error {
		if err := q.retainGuard(ctx, key, rev); err != nil {
			return err
		}
		active, err := readSource(ctx, q.st)
		if err != nil || !active.Fresh || active.Revision != rev || active.graph == nil ||
			(&orphanEvidence{source: active}).referenced(key) {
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
	// Read absence through the member recorded by the journal.
	native, err := q.writerOn(ctx, entryMember(entry))
	if err != nil {
		return false, err
	}
	absent := func() bool {
		if !reconcile.WorkloadQuiescent(ctx, native) {
			return false
		}
		if key.Kind == manifest.InstanceKind {
			return native.ProveProjectInstanceIdentityAbsent(ctx, key.Name, entry.Applied.NativeUUID, entry.Applied.Marker.Resource.String())
		}
		if native.CheckVolumeProject(ctx) != nil {
			return false
		}
		volume, _, err := native.GetCustomVolume(ctx, key.Pool, key.Name)
		return volume == nil && api.StatusErrorCheck(err, http.StatusNotFound)
	}
	if !absent() {
		return false, nil
	}
	if entry.Launch == nil {
		if err := guard(); err != nil {
			return false, err
		}
		return true, q.store.ForgetAbsent(ctx, key, rev, entry.Applied.Marker)
	}
	// Only the broker of the instance's own member proves revocation.
	launch, err := q.launcherFor(entryMember(entry))
	if err != nil {
		return false, err
	}
	if launch == nil {
		return false, &bindingError{
			reason:   "secret_binding_pending",
			detail:   formatMemberContext(entryMember(entry), "secret launcher not ready to finalize retired instance"),
			nextStep: "Wait for the secret broker launcher to initialize.",
		}
	}
	prepared, err := launch.policy(ctx, q.store)
	if err != nil || prepared.Source != rev {
		return false, &bindingError{
			reason:   "policy_not_prepared",
			detail:   formatMemberContext(entryMember(entry), "finalization waiting on prepared policy for active revision"),
			nextStep: "Wait for the policy controller to publish the revocation bundle.",
		}
	}
	ack, err := readBrokerAck(ctx, launch.rpc, prepared.Revision)
	if err != nil {
		return false, &bindingError{
			reason:   "broker_ack_missing",
			detail:   formatMemberContext(entryMember(entry), "finalization waiting on broker policy acknowledgement"),
			nextStep: "Wait for the broker to acknowledge the updated policy.",
		}
	}
	if !absent() {
		return false, reconcile.ErrGuard
	}
	if err := guard(); err != nil {
		return false, err
	}
	return true, q.store.FinalizeAbsentInstance(ctx, entry, rev, ack, brokerAckMaxAge)
}
