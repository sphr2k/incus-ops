package journal

import (
	"context"

	"github.com/google/uuid"
	"github.com/sphr2k/incus-ops/internal/policy"
)

// RefreshClaim is a non-secret outbox record. Consumed is persisted before
// admitting a native restart. A crash may lose a restart but never replays it
// solely because a broker response or controller process was lost.
type RefreshClaim struct {
	Revision policy.Revision
	Session  uuid.UUID
	Startup  uuid.UUID
	Event    uuid.UUID
	ID       uuid.UUID
	// Activation records what the claim was admitted for:
	// policy.ActivationRestart or policy.ActivationLive.
	Activation string
	Consumed   bool
}

func (c RefreshClaim) valid() bool {
	return c.Revision.Valid() && c.Session != uuid.Nil && c.Startup != uuid.Nil && c.Event != uuid.Nil && c.ID != uuid.Nil
}

func checkRefreshBinding(h *header, source Revision, expected policy.Revision, binding string) error {
	if h == nil {
		return ErrStale
	}
	// The expected revision names the broker: epochs are unique per broker.
	current := h.policyByEpoch(expected.Epoch)
	if current == nil || h.Active != source || current.Source != source || current.Revision != expected {
		return ErrStale
	}
	snapshot, err := policy.DecodeBundle(current.Data)
	if err != nil {
		return ErrWrongJournal
	}
	for _, grant := range snapshot.Bundle.Bindings {
		if grant.ID == binding && grant.RefreshInterval > 0 {
			return nil
		}
	}
	return ErrUnsafe
}

// PrepareRefreshClaim durably reserves the same ID for retries of one event.
func (j *Journal) PrepareRefreshClaim(ctx context.Context, source Revision, binding string, expected policy.Revision, session, startup, event uuid.UUID, activation string) (RefreshClaim, error) {
	claim := RefreshClaim{Revision: expected, Session: session, Startup: startup, Event: event, ID: uuid.New(), Activation: activation}
	if !claim.valid() || (activation != policy.ActivationRestart && activation != policy.ActivationLive) || !policy.ValidBindingID(binding) {
		return RefreshClaim{}, ErrUnsafe
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	err := j.modify(ctx, newDocument(headerID, document{}), func(doc *document) error {
		h := doc.Header
		if err := checkRefreshBinding(h, source, expected, binding); err != nil {
			return err
		}
		if before, ok := h.RefreshClaims[binding]; ok && before.Session == session && before.Startup == startup && before.Event == event {
			claim = before
			if before.Revision != expected {
				// A previously admitted event never acquires new authority
				// merely because the source revision advanced.
				claim.Consumed = true
			}
			return nil
		}
		if h.RefreshClaims == nil {
			h.RefreshClaims = make(map[string]RefreshClaim)
		}
		h.RefreshClaims[binding] = claim
		return nil
	})
	return claim, err
}

func (j *Journal) ConsumeRefreshClaim(ctx context.Context, source Revision, binding string, expected RefreshClaim) (bool, error) {
	if !expected.valid() || expected.Consumed {
		return false, ErrUnsafe
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	consumed := false
	err := j.modify(ctx, newDocument(headerID, document{}), func(doc *document) error {
		h := doc.Header
		if err := checkRefreshBinding(h, source, expected.Revision, binding); err != nil {
			return err
		}
		before, ok := h.RefreshClaims[binding]
		if !ok || before.ID != expected.ID {
			return ErrStale
		}
		if before.Consumed {
			return nil
		}
		if before != expected {
			return ErrStale
		}
		before.Consumed = true
		h.RefreshClaims[binding] = before
		consumed = true
		return nil
	})
	return consumed, err
}
