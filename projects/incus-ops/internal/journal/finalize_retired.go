package journal

import (
	"context"
	"reflect"
	"time"

	"github.com/cosi-project/runtime/pkg/state"

	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
)

// FinalizeAbsentInstance forgets a settled retired instance after the caller
// proves native absence. It cannot settle an operation or change Incus state.
func (j *Journal) FinalizeAbsentInstance(ctx context.Context, expected Entry, rev Revision, ack policy.Ack, maxAckAge time.Duration) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.ready(ctx); err != nil {
		return err
	}
	h, err := j.readHeader(ctx)
	if err != nil {
		return err
	}
	if rev.Generation == 0 || h.Active != rev {
		return ErrStale
	}
	key := expected.Key
	if key.Kind != manifest.InstanceKind || manifest.ManagementName(key.Name) || key.Member != "" || len(h.Snapshot) == 0 {
		return ErrUnsafe
	}
	set, err := j.DecodeSnapshot(h.Snapshot)
	if err != nil {
		return err
	}
	for _, instance := range set.Instances {
		if instanceKey(instance) == key {
			return ErrUnsafe
		}
	}
	id, err := j.entryKeyID(key)
	if err != nil {
		return err
	}
	pointer := entryPointer(id)
	current, err := j.state.Get(ctx, pointer)
	if state.IsNotFoundError(err) {
		return nil
	}
	if err != nil {
		return ErrUnavailable
	}
	entry := current.(*entryResource).TypedSpec().Entry
	if entry == nil || !reflect.DeepEqual(*entry, expected) {
		return ErrStale
	}
	if entry.Pending != nil {
		return ErrPending
	}
	if entry.Applied == nil {
		// An empty document or settled history may remain after a completed prune.
		if entry.Launch != nil {
			return ErrUnsafe
		}
	} else if entry.Applied.Revision.Generation >= rev.Generation || entry.Applied.Revision.Generation == 0 {
		return ErrUnsafe
	}
	if entry.Launch != nil {
		if err := j.checkRetiredLaunch(ctx, entry, rev, ack, maxAckAge); err != nil {
			return err
		}
	}
	if err := j.state.Destroy(ctx, pointer); err != nil {
		j.faulted = true
		return ErrUnavailable
	}
	return nil
}
