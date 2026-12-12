package journal

import (
	"context"
	"slices"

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
	Wrapper    Digest `json:",omitempty"`
}

func (l Launch) valid(key manifest.Identity, applied *Applied) bool {
	return key.Kind == manifest.InstanceKind && applied != nil && l.ResourceID != uuid.Nil &&
		applied.Marker.Resource == l.ResourceID && policy.ValidBindingID(l.BindingID) &&
		l.Generation != 0 && l.Contract.valid() && l.Origin.valid() &&
		(l.Wrapper == "" || l.Wrapper.valid())
}

// ResumeBound clears Retain for an explicitly desired instance after the
// staging applier verifies the held native instance and its ownership.
func (j *Journal) ResumeBound(ctx context.Context, key manifest.Identity, revision Revision, marker Marker) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.ready(ctx); err != nil {
		return err
	}
	h, err := j.readHeader(ctx)
	if err != nil {
		return err
	}
	if h.Active != revision || !slices.Contains(h.Bound, key) {
		return ErrStale
	}
	if granted, err := h.grantsKey(key); err != nil || granted {
		if err != nil {
			return err
		}
		return ErrStale
	}
	return j.editEntry(ctx, key, func(entry *Entry) error {
		if entry.Pending != nil {
			return ErrPending
		}
		if entry.Applied == nil || !entry.Applied.Retained || entry.Applied.Marker != marker {
			return ErrOwnership
		}
		entry.Applied.Retained = false
		return nil
	})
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
	// The grant must come from the policy of the broker on the member the
	// instance was applied on.
	recorded, err := j.readEntry(ctx, key)
	if err != nil {
		return err
	}
	current := h.policyOf(recordMember(&recorded))
	if h.Active != revision || current == nil || current.Source != revision || current.Revision != expected ||
		launch.Generation > expected.Generation {
		return ErrStale
	}
	snapshot, err := policy.DecodeBundle(current.Data)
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
