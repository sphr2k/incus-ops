package journal

import (
	"context"
	"reflect"
	"slices"
	"time"

	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
)

// ResetMissingBoundInstance forgets a lost incarnation after the caller
// establishes native absence and operation quiescence. It fences that proof
// against the full journal record and the acknowledged policy of its broker.
func (j *Journal) ResetMissingBoundInstance(ctx context.Context, expected Entry, rev Revision, ack policy.Ack, maxAckAge time.Duration) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.ready(ctx); err != nil {
		return err
	}
	key := expected.Key
	if key.Kind != manifest.InstanceKind || manifest.ManagementName(key.Name) {
		return ErrUnsafe
	}
	h, err := j.readHeader(ctx)
	if err != nil {
		return err
	}
	if rev.Generation == 0 || h.Active != rev || !slices.Contains(h.Bound, key) {
		return ErrStale
	}
	return j.editEntry(ctx, key, func(entry *Entry) error {
		if !reflect.DeepEqual(entry.Applied, expected.Applied) || !reflect.DeepEqual(entry.Launch, expected.Launch) ||
			!reflect.DeepEqual(entry.Pending, expected.Pending) || entry.RebuildCleanup != expected.RebuildCleanup {
			return ErrStale
		}
		if entry.Applied == nil {
			return ErrOwnership
		}
		if pending := entry.Pending; pending != nil {
			if j.inFlight[pending.ID] {
				return ErrPending
			}
			if pending.Member != entry.Applied.Member || (!pending.RetainsResource(entry.Applied.Marker.Resource) &&
				(pending.Action != Delete || pending.Marker.Resource != entry.Applied.Marker.Resource)) {
				return ErrOwnership
			}
		}

		// A staged instance can have a grant before it has a Launch record.
		// Require the broker's exact current policy in both cases.
		current := h.policyOf(entry.Applied.Member)
		if current == nil || current.Source != rev || !ack.Current(current.Revision, time.Now(), maxAckAge) {
			return ErrPending
		}
		if entry.Launch != nil {
			if err := j.checkRetiredLaunch(ctx, entry, rev, ack, maxAckAge); err != nil {
				return err
			}
		}
		granted, err := h.grantsKey(key)
		if err != nil {
			return err
		}
		if granted {
			return ErrPending
		}
		snapshot, err := policy.DecodeBundle(current.Data)
		if err != nil || snapshot.Revision != current.Revision {
			return ErrWrongJournal
		}
		// Other grants may be waiting for material. Every reported ready
		// grant must nevertheless belong to the acknowledged publication.
		for _, id := range ack.Ready {
			if !slices.ContainsFunc(snapshot.Bundle.Bindings, func(grant policy.Binding) bool {
				return grant.ID == id
			}) {
				return ErrPending
			}
		}
		if pending := entry.Pending; pending != nil {
			entry.RetiredIntents = append(entry.RetiredIntents, RetiredIntent{
				Member: pending.Member, IntentID: pending.ID, Operation: pending.Operation,
				Revision: pending.Revision, SettledAt: rev, Action: pending.Action,
				Phase: pending.Phase, Marker: pending.Marker,
			})
		}
		entry.Pending = nil
		entry.RebuildCleanup = RebuildCleanup{}
		entry.Applied = nil
		entry.Launch = nil
		entry.CertificateApplication = nil
		entry.Started = false
		entry.StartAttempts = 0
		entry.LastStart = time.Time{}
		return nil
	})
}
