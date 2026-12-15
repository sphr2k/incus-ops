package journal

import (
	"context"
	"maps"

	"github.com/google/uuid"
)

// BrokerPin is the pinned self-signed control certificate of one member
// broker incarnation (ADR-042). The reconciler reads the certificate the
// broker published on its own volume through the Incus API once per
// incarnation and accepts that broker by this pin only. It holds no key.
type BrokerPin struct {
	// Incarnation is the broker instance's volatile.uuid. A recreated
	// broker is a new incarnation whose certificate is read again.
	Incarnation uuid.UUID
	// Certificate is the SHA-256 of the broker's certificate DER.
	Certificate Digest
}

func (p BrokerPin) valid() bool { return p.Incarnation != uuid.Nil && p.Certificate.valid() }

// BrokerPins returns the pinned member brokers by enrollment.
func (j *Journal) BrokerPins(ctx context.Context) (map[uuid.UUID]BrokerPin, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.ready(ctx); err != nil {
		return nil, err
	}
	h, err := j.readHeader(ctx)
	if err != nil {
		return nil, err
	}
	return maps.Clone(h.BrokerPins), nil
}

// RecordBrokerPin pins the broker of an enrolled member. It replaces the pin
// of an earlier incarnation; within one incarnation the pin never changes.
func (j *Journal) RecordBrokerPin(ctx context.Context, member uuid.UUID, pin BrokerPin) error {
	if _, ok := j.EnrolledMember(member); !ok || !pin.valid() {
		return ErrUnsafe
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.modify(ctx, newDocument(headerID, document{}), func(d *document) error {
		h := d.Header
		if h == nil {
			return ErrWrongJournal
		}
		if old, ok := h.BrokerPins[member]; ok && old.Incarnation == pin.Incarnation {
			if old != pin {
				return ErrUnsafe
			}
			return nil
		}
		if h.BrokerPins == nil {
			h.BrokerPins = make(map[uuid.UUID]BrokerPin)
		}
		h.BrokerPins[member] = pin
		return nil
	})
}

// DeleteBrokerPin forgets a member's broker pin, as unenrolling the member
// does. Deleting an absent pin succeeds.
func (j *Journal) DeleteBrokerPin(ctx context.Context, member uuid.UUID) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.modify(ctx, newDocument(headerID, document{}), func(d *document) error {
		h := d.Header
		if h == nil {
			return ErrWrongJournal
		}
		delete(h.BrokerPins, member)
		return nil
	})
}
