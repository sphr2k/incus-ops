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
	if pending == nil || pending.Revision.Generation >= rev.Generation || q.native == nil {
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
	if !q.native.AuthoritativeInventory(ctx) {
		return false, nil
	}
	if pending.Operation == uuid.Nil {
		if !q.native.NoActiveProjectOperations(ctx) {
			return false, nil
		}
	} else {
		op, err := q.native.Operation(ctx, pending.Operation)
		switch {
		case op == nil && api.StatusErrorCheck(err, http.StatusNotFound):
			if !q.native.NoActiveProjectOperations(ctx) {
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
		instance, _, err := q.native.GetInstance(ctx, key.Name)
		absent = instance == nil && api.StatusErrorCheck(err, http.StatusNotFound)
	case manifest.StorageVolumeKind:
		if err := q.native.CheckVolumeProject(ctx); err != nil {
			return false, err
		}
		volume, _, err := q.native.GetCustomVolume(ctx, key.Pool, key.Name)
		absent = volume == nil && api.StatusErrorCheck(err, http.StatusNotFound)
	}
	if !absent {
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
	if err := q.retainGuard(ctx, key, rev); err != nil {
		return false, err
	}
	err := q.store.SettleAbsent(ctx, entry, rev, ack, brokerAckMaxAge)
	return err == nil, err
}
