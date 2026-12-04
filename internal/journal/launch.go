package journal

import (
	"context"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
)

// Launch records the authorized incarnation and digest of an immutable contract.
// The contract itself lives on the private contract volume, outside the journal.
type Launch struct {
	ResourceID uuid.UUID
	BindingID  string
	Generation uint64
	Contract   Digest
	Origin     Digest
}

func (l Launch) valid(key manifest.Identity, applied *Applied) bool {
	return key.Kind == manifest.InstanceKind && applied != nil && l.ResourceID != uuid.Nil &&
		applied.Marker.Resource == l.ResourceID && policy.ValidBindingID(l.BindingID) &&
		l.Generation != 0 && l.Contract.valid() && l.Origin.valid()
}

// RecordLaunch is the durable fence between publishing immutable bytes and
// attaching their mount. It verifies the grant against the policy outbox in
// the same journal transaction as the incarnation and active Git revision.
func (j *Journal) RecordLaunch(ctx context.Context, key manifest.Identity, revision Revision, expected policy.Revision, launch Launch) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.ready(ctx); err != nil {
		return err
	}
	h, err := j.readHeader(ctx)
	if err != nil {
		return err
	}
	if h.Active != revision || h.Policy == nil || h.Policy.Source != revision || h.Policy.Revision != expected ||
		launch.Generation > expected.Generation {
		return ErrStale
	}
	snapshot, err := policy.DecodeBundle(h.Policy.Data)
	if err != nil {
		return ErrWrongJournal
	}
	for _, binding := range snapshot.Bundle.Bindings {
		if binding.ID != launch.BindingID || binding.ResourceID != launch.ResourceID || policyTarget(binding) != key {
			continue
		}
		return j.editEntry(ctx, key, func(entry *Entry) error {
			if entry.Pending != nil {
				return ErrPending
			}
			if !launch.valid(key, entry.Applied) || entry.Applied.Retained {
				return ErrOwnership
			}
			entry.Launch = &launch
			return nil
		})
	}
	return ErrOwnership
}
