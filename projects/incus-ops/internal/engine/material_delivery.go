package engine

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/brokercontrol"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/material"
	"github.com/sphr2k/incus-ops/internal/policy"
)

// Material delivery reasons reported by the policy controller.
const (
	materialDelivered   = "material_delivered"
	materialUnavailable = "material_unavailable"
	materialDenied      = "material_denied"
	materialPushBlocked = "material_push_blocked"
)

// materialDelivery is the reconciler's side of central material delivery: the
// authority resolves each acknowledged binding from the reconciler's own
// credentials, and the result is pushed to the broker, which only serves the
// resident bytes. It remembers what it issued as metadata; material bytes
// stay inside the authority and the bundle in flight.
type materialDelivery struct {
	authority *material.Authority
	now       func() time.Time

	mu     sync.Mutex
	issued map[string]issuedMaterial
}

// issuedMaterial identifies one delivered generation. It holds no material.
type issuedMaterial struct {
	session     uuid.UUID
	revision    policy.Revision
	incarnation uuid.UUID
	generation  string
	issuedAt    time.Time
	freshUntil  time.Time
}

// renewAt is when the generation is resolved again: at half of its freshness
// window, so a provider outage leaves the other half to recover.
func (m issuedMaterial) renewAt() time.Time {
	return m.issuedAt.Add(m.freshUntil.Sub(m.issuedAt) / 2)
}

func newMaterialDelivery(authority *material.Authority) *materialDelivery {
	return &materialDelivery{authority: authority, now: time.Now, issued: make(map[string]issuedMaterial)}
}

// deliver resolves and pushes material for every binding of the acknowledged
// policy that has none, or whose generation is due for renewal or no longer
// resident on the broker. Bindings progress independently. It returns a
// digest of the delivered generations and the worst outstanding reason.
func (d *materialDelivery) deliver(ctx context.Context, rpc *brokercontrol.Client, protected material.ProtectedIndex,
	revision policy.Revision, bindings []policy.Binding,
) (journal.Digest, string) {
	status, err := rpc.GetStatus(ctx)
	if err != nil {
		return "", materialPushBlocked
	}
	session, err := uuid.Parse(status.GetSession())
	if err != nil || session == uuid.Nil {
		return "", materialPushBlocked
	}
	now := d.now()
	active := make(map[string]bool, len(bindings))
	reason := materialDelivered
	worse := func(next string) {
		// Denial outranks an outage, which outranks a blocked push.
		rank := map[string]int{materialDelivered: 0, materialPushBlocked: 1, materialUnavailable: 2, materialDenied: 3}
		if rank[next] > rank[reason] {
			reason = next
		}
	}
	for _, binding := range bindings {
		active[binding.ID] = true
		d.mu.Lock()
		current, known := d.issued[binding.ID]
		d.mu.Unlock()
		resident := known && current.session == session && current.revision == revision && current.incarnation == binding.ResourceID
		if resident {
			_, confirmErr := brokercontrol.ConfirmMaterial(status, brokercontrol.Scope{}, revision, session, binding.ID,
				binding.ResourceID, current.generation, now, brokerAckMaxAge)
			resident = confirmErr == nil
		}
		if resident && now.Before(current.renewAt()) {
			continue
		}
		// A renewal must read the provider again; a first delivery or a
		// re-delivery to a new broker session may reuse a recent snapshot.
		var freshSince time.Time
		if resident {
			freshSince = current.issuedAt
		}
		result, err := d.authority.ResolveBinding(ctx, protected, revision, session, binding, freshSince)
		if err != nil {
			if errors.Is(err, material.ErrSourceDenied) || errors.Is(err, material.ErrSourceMissing) || errors.Is(err, material.ErrProtectedSource) {
				d.forget(binding.ID)
				worse(materialDenied)
			} else {
				worse(materialUnavailable)
			}
			continue
		}
		bundle := result.Bundle
		err = rpc.PushMaterialBundle(ctx, bundle)
		clear(bundle.Env)
		clear(bundle.Files)
		if err != nil {
			worse(materialPushBlocked)
			continue
		}
		d.mu.Lock()
		d.issued[binding.ID] = issuedMaterial{session: session, revision: revision, incarnation: binding.ResourceID,
			generation: bundle.MaterialGeneration, issuedAt: bundle.IssuedAt, freshUntil: bundle.FreshUntil}
		d.mu.Unlock()
	}
	d.authority.RetainBindings(active)
	d.mu.Lock()
	defer d.mu.Unlock()
	generations := make([]string, 0, len(d.issued))
	for id, issued := range d.issued {
		if !active[id] {
			delete(d.issued, id)
			continue
		}
		generations = append(generations, id+"="+issued.generation)
	}
	slices.Sort(generations)
	data, _ := json.Marshal(generations)
	return journal.Hash(data), reason
}

func (d *materialDelivery) forget(binding string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.issued, binding)
}

// confirm is the native dispatch fence: the broker must hold, for its current
// session and the acknowledged policy, exactly the generation issued for this
// incarnation, and it must still be fresh.
func (d *materialDelivery) confirm(ctx context.Context, rpc *brokercontrol.Client, revision policy.Revision, binding policy.Binding) error {
	d.mu.Lock()
	issued, known := d.issued[binding.ID]
	d.mu.Unlock()
	if !known || issued.revision != revision || issued.incarnation != binding.ResourceID {
		return errBinding
	}
	status, err := rpc.GetStatus(ctx)
	if err != nil {
		return errBinding
	}
	if _, err := brokercontrol.ConfirmMaterial(status, brokercontrol.Scope{}, revision, issued.session, binding.ID,
		binding.ResourceID, issued.generation, d.now(), brokerAckMaxAge); err != nil {
		return errBinding
	}
	return nil
}
