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
			!reflect.DeepEqual(entry.CertificateApplication, expected.CertificateApplication) {
			return ErrStale
		}
		if entry.Applied == nil {
			return ErrOwnership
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
		entry.Applied = nil
		entry.Launch = nil
		entry.CertificateApplication = nil
		return nil
	})
}

// checkRetiredLaunch runs under the journal mutex, fencing policy rotation
// while checking revocation of the recorded launch.
func (j *Journal) checkRetiredLaunch(ctx context.Context, entry *Entry, rev Revision, ack policy.Ack, maxAckAge time.Duration) error {
	h, err := j.readHeader(ctx)
	if err != nil {
		return err
	}
	// Only the broker of the launch's own member can prove its revocation.
	current := h.policyOf(recordMember(entry))
	if current == nil || current.Source != rev || current.Revision.Generation < entry.Launch.Generation ||
		!ack.Current(current.Revision, time.Now(), maxAckAge) || slices.Contains(ack.Ready, entry.Launch.BindingID) {
		return ErrPending
	}
	snapshot, err := policy.DecodeBundle(current.Data)
	if err != nil || snapshot.Revision != current.Revision {
		return ErrWrongJournal
	}
	for _, binding := range snapshot.Bundle.Bindings {
		if policyTarget(binding) == entry.Key || binding.ID == entry.Launch.BindingID {
			return ErrPending
		}
	}
	return nil
}
