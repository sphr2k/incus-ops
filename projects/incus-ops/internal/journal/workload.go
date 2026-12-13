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
// absence or identify the same incarnation and establish its recorded effect.
func (j *Journal) ReplanWorkload(ctx context.Context, expected Entry, rev Revision, missing bool, observedUpdate Digest, observedRoot Digest) error {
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
		if !reflect.DeepEqual(entry.Pending, expected.Pending) || !reflect.DeepEqual(entry.Applied, expected.Applied) || entry.RebuildCleanup != expected.RebuildCleanup {
			return ErrStale
		}
		if pending := entry.Pending; pending != nil {
			if j.inFlight[pending.ID] || pending.Phase == Prepared || pending.Phase == Verified {
				return ErrPending
			}
			switch pending.Action {
			case Create, Adopt, Update, Power:
			case Rebuild:
				if !missing && observedRoot == "" {
					return ErrUnsafe
				}
			default:
				return ErrUnsafe
			}
		}
		if observedUpdate != "" {
			pending := entry.Pending
			if missing || !observedUpdate.valid() || pending == nil || pending.Action != Update ||
				pending.RevokeBinding || pending.OCIConfigRepair || entry.Applied == nil || entry.Launch != nil {
				return ErrUnsafe
			}
			// This is an ownership readback, not a successful application.
			entry.Applied.Marker = pending.Marker
			entry.Applied.Postcondition = observedUpdate
			entry.Applied.OwnedFields = ownership.ProjectionFields(entry.Applied.OwnedFields, pending.OwnedFields)
		}
		if observedRoot != "" {
			pending := entry.Pending
			if entry.Applied == nil || missing || observedUpdate != "" || pending == nil || pending.Action != Rebuild ||
				pending.Marker != entry.Applied.Marker || pending.BaseImage != observedRoot || !pending.RebuildFrom.valid() || observedRoot == pending.RebuildFrom ||
				!pending.RootSource.valid() || entry.Applied.Retained || entry.Applied.Lifecycle != Disposable ||
				entry.Applied.NativeUUID != pending.NativeUUID || pending.NativeUUID == "" {
				return ErrUnsafe
			}
			// Only the root is known to have changed. The previous application
			// still supplies ownership, and current desired drives config repair.
			entry.Applied.RootSource = pending.RootSource
			entry.RebuildCleanup = RebuildCleanup{Previous: pending.RebuildFrom, Current: observedRoot}
			recordPower(entry, false)
		}
		if missing {
			// Even before RecordLaunch, a staged instance may have a grant.
			if entry.Launch != nil || (entry.Applied != nil && entry.Key.Kind == manifest.InstanceKind && slices.Contains(h.Bound, entry.Key)) {
				return ErrOwnership
			}
			if entry.Applied != nil && entry.Key.Kind == manifest.InstanceKind {
				h, err := j.readHeader(ctx)
				if err != nil {
					return err
				}
				if slices.Contains(h.Bound, entry.Key) {
					return ErrOwnership
				}
			}
			if pending := entry.Pending; pending != nil {
				entry.RetiredIntents = append(entry.RetiredIntents, RetiredIntent{
					Member: pending.Member, IntentID: pending.ID, Operation: pending.Operation,
					Revision: pending.Revision, SettledAt: rev, Action: pending.Action,
					Phase: pending.Phase, Marker: pending.Marker,
				})
			}
			entry.RebuildCleanup = RebuildCleanup{}
			entry.Applied = nil
			entry.Started = false
			entry.StartAttempts = 0
			entry.LastStart = time.Time{}
		}
		entry.Pending = nil
		return nil
	})
}

// CompleteRebuildCleanup clears the saved source of stale OCI defaults after
// the current root's configuration has been checked and repaired.
func (j *Journal) CompleteRebuildCleanup(ctx context.Context, expected Entry, rev Revision) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.checkActive(ctx, rev); err != nil {
		return err
	}
	return j.editEntry(ctx, expected.Key, func(entry *Entry) error {
		if entry.Pending != nil || entry.RebuildCleanup != expected.RebuildCleanup ||
			!reflect.DeepEqual(entry.Applied, expected.Applied) {
			return ErrStale
		}
		entry.RebuildCleanup = RebuildCleanup{}
		return nil
	})
}

func validImageEvidence(key manifest.Identity, action Action, target, previous Digest) bool {
	if target == "" && previous == "" {
		return true // Legacy intents may have no image evidence.
	}
	return key.Kind == manifest.InstanceKind && target.valid() &&
		((action == Create && previous == "") || (action == Rebuild && previous.valid()))
}
