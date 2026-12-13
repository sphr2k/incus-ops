package journal

import (
	"context"
	"reflect"
	"slices"
	"time"

	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/ownership"
)

// ReplanWorkload releases compatibility records after authoritative native
// readback. The caller must establish operation quiescence and either prove
// absence or prove that the recorded effect did not change the incarnation.
func (j *Journal) ReplanWorkload(ctx context.Context, expected Entry, rev Revision, missing bool, observedUpdate Digest) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	h, err := j.readHeader(ctx)
	if err != nil {
		return err
	}
	if h.Active.Generation == 0 || h.Active != rev {
		return ErrStale
	}
	return j.editEntry(ctx, expected.Key, func(entry *Entry) error {
		if !reflect.DeepEqual(entry.Pending, expected.Pending) || !reflect.DeepEqual(entry.Applied, expected.Applied) {
			return ErrStale
		}
		if pending := entry.Pending; pending != nil {
			if j.inFlight[pending.ID] || pending.Phase == Prepared || pending.Phase == Verified {
				return ErrPending
			}
			switch pending.Action {
			case Create, Adopt, Update, Power, Rebuild:
			default:
				return ErrUnsafe
			}
		}
		if observedUpdate != "" {
			pending := entry.Pending
			if missing || !observedUpdate.valid() || pending == nil || pending.Action != Update ||
				pending.RevokeBinding || entry.Applied == nil || entry.Launch != nil {
				return ErrUnsafe
			}
			// This is an ownership readback, not a successful application.
			entry.Applied.Marker = pending.Marker
			entry.Applied.Postcondition = observedUpdate
			entry.Applied.OwnedFields = ownership.ProjectionFields(entry.Applied.OwnedFields, pending.OwnedFields)
		}
		if missing {
			// Even before RecordLaunch, a staged instance may have a grant.
			if entry.Launch != nil || (entry.Applied != nil && entry.Key.Kind == manifest.InstanceKind && slices.Contains(h.Bound, entry.Key)) {
				return ErrOwnership
			}
			if pending := entry.Pending; pending != nil {
				entry.RetiredIntents = append(entry.RetiredIntents, RetiredIntent{
					Member: pending.Member, IntentID: pending.ID, Operation: pending.Operation,
					Revision: pending.Revision, SettledAt: rev, Action: pending.Action,
					Phase: pending.Phase, Marker: pending.Marker,
				})
			}
			entry.Applied = nil
			entry.Started = false
			entry.StartAttempts = 0
			entry.LastStart = time.Time{}
		}
		entry.Pending = nil
		return nil
	})
}
