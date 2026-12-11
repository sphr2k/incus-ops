package engine

import (
	"context"
	"net/http"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
)

func (q *workQueue) settleRetired(ctx context.Context, entry journal.Entry, rev journal.Revision) (bool, error) {
	pending := entry.Pending
	if pending == nil || pending.Revision.Generation >= rev.Generation || (q.native == nil && !q.clustered()) {
		return false, nil
	}
	switch pending.Phase {
	case journal.Submitting, journal.Submitted, journal.Uncertain:
	default:
		return false, nil
	}
	key := entry.Key
	if err := q.retainGuard(ctx, key, rev); err != nil {
		return false, err
	}
	// Operation and absence evidence come from the member the operation was
	// pinned to; another member's 404 proves nothing about it.
	native, err := q.writerOn(ctx, entryMember(entry))
	if err != nil {
		return false, err
	}
	if !native.AuthoritativeInventory(ctx) {
		return false, nil
	}
	if pending.Operation == uuid.Nil {
		if !native.NoActiveProjectOperations(ctx) {
			return false, nil
		}
	} else {
		op, err := native.Operation(ctx, pending.Operation)
		switch {
		case op == nil && api.StatusErrorCheck(err, http.StatusNotFound):
			if !native.NoActiveProjectOperations(ctx) {
				return false, nil
			}
		case err == nil && op != nil && op.ID == pending.Operation.String() && incusapi.TerminalOperationStatus(op.StatusCode):
		default:
			return false, nil
		}
	}
	var absent bool
	switch key.Kind {
	case manifest.InstanceKind:
		instance, _, err := native.GetInstance(ctx, key.Name)
		absent = instance == nil && api.StatusErrorCheck(err, http.StatusNotFound)
	case manifest.StorageVolumeKind:
		if err := native.CheckVolumeProject(ctx); err != nil {
			return false, err
		}
		volume, _, err := native.GetCustomVolume(ctx, key.Pool, key.Name)
		absent = volume == nil && api.StatusErrorCheck(err, http.StatusNotFound)
	}
	if !absent {
		return false, nil
	}
	var ack policy.Ack
	if entry.Launch != nil {
		launch, err := q.launcherFor(entryMember(entry))
		if launch == nil && err == nil {
			return false, errBinding
		}
		if err != nil {
			return false, err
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
	if err := q.retainGuard(ctx, key, rev); err != nil {
		return false, err
	}
	err = q.store.SettleAbsent(ctx, entry, rev, ack, brokerAckMaxAge)
	return err == nil, err
}
