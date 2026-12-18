package engine

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/brokercontrol"
	pb "github.com/sphr2k/incus-ops/internal/brokercontrol/wire/v1"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/material"
	"github.com/sphr2k/incus-ops/internal/policy"
)

// bindingRetention shares one authority between the material deliveries of
// several brokers. Each delivery reports the bindings of its own broker; the
// authority keeps the state of every binding some broker still serves, so one
// member's round never drops another member's counters.
type bindingRetention struct {
	authority *material.Authority

	mu     sync.Mutex
	active map[string]map[string]bool
}

func newBindingRetention(authority *material.Authority) *bindingRetention {
	return &bindingRetention{authority: authority, active: make(map[string]map[string]bool)}
}

// delivery returns the material delivery of the broker named lane, or nil
// while the reconciler is not the material authority.
func (r *bindingRetention) delivery(lane string) *materialDelivery {
	if r == nil || r.authority == nil {
		return nil
	}
	d := newMaterialDelivery(r.authority)
	d.retention, d.lane = r, lane
	return d
}

func (r *bindingRetention) retain(lane string, active map[string]bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.active[lane] = maps.Clone(active)
	union := make(map[string]bool)
	for _, bindings := range r.active {
		maps.Copy(union, bindings)
	}
	r.authority.RetainBindings(union)
}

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
	// retention is set when several brokers' deliveries share the
	// authority; lane names this delivery's broker in it.
	retention *bindingRetention
	lane      string

	mu     sync.Mutex
	issued map[string]issuedMaterial
	// retry holds off a binding after a failed delivery.
	retry map[string]deliveryRetry
	// last is the policy most recently delivered for, so its material can be
	// renewed while a newer policy is not acknowledged yet.
	last *deliveredPolicy
}

type deliveryRetry struct {
	after          time.Time
	attempts       int
	reason         string
	granularReason string
	errMsg         string
	actionable     bool
	nextStep       string
}

type deliveredPolicy struct {
	protected material.ProtectedIndex
	revision  policy.Revision
	bindings  []policy.Binding
}

const (
	deliveryRetryBase = 5 * time.Second
	deliveryRetryMax  = 2 * time.Minute
)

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
	return &materialDelivery{authority: authority, now: time.Now, issued: make(map[string]issuedMaterial), retry: make(map[string]deliveryRetry)}
}

// deliver resolves and pushes material for every binding of the acknowledged
// policy that has none, or whose generation is due for renewal or no longer
// resident on the broker. Bindings progress independently, and a failed one
// is retried with a growing delay. It returns a digest of the delivered
// generations and the worst outstanding reason.
func (d *materialDelivery) deliver(ctx context.Context, rpc *brokercontrol.Client, protected material.ProtectedIndex,
	revision policy.Revision, bindings []policy.Binding,
) (journal.Digest, string) {
	d.mu.Lock()
	d.last = &deliveredPolicy{protected: protected, revision: revision, bindings: slices.Clone(bindings)}
	d.mu.Unlock()
	status, err := rpc.GetStatus(ctx)
	if err != nil {
		return "", materialPushBlocked
	}
	session, err := uuid.Parse(status.GetSession())
	if err != nil || session == uuid.Nil {
		return "", materialPushBlocked
	}
	// One instant for the whole round: bindings that share a provider source
	// share its read.
	now := d.now()
	active := make(map[string]bool, len(bindings))
	reason := materialDelivered
	for _, binding := range bindings {
		active[binding.ID] = true
		d.mu.Lock()
		current, known := d.issued[binding.ID]
		retry, failed := d.retry[binding.ID]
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
		if failed && now.Before(retry.after) {
			reason = worseDelivery(reason, retry.reason)
			continue
		}
		// The broker keeps its resident revision for its whole session and
		// rejects a lower one; continue above it.
		if held := status.GetMaterial()[binding.ID]; held != nil && held.GetIncarnation() == binding.ResourceID.String() {
			d.authority.ObserveResident(binding.ID, binding.ResourceID, held.GetMaterialRevision())
		}
		// A renewal must read the provider again in this round. A first
		// delivery, or one to a new broker session, may reuse a snapshot the
		// provider's own maximum age still allows.
		var freshSince time.Time
		if resident {
			freshSince = now
		}
		failure := ""
		granularReason := ""
		errMsg := ""
		actionable := false
		nextStep := ""
		result, err := d.authority.ResolveBinding(ctx, protected, revision, session, binding, freshSince)
		switch {
		case errors.Is(err, material.ErrSourceMissing):
			d.forget(binding.ID)
			failure = materialDenied
			granularReason = "secret_key_missing"
			errMsg = err.Error()
			actionable = true
			nextStep = "Create or verify the missing secret key in the SecretProvider."
		case errors.Is(err, material.ErrSourceDenied) || errors.Is(err, material.ErrProtectedSource):
			d.forget(binding.ID)
			failure = materialDenied
			granularReason = "secret_material_denied"
			errMsg = err.Error()
			actionable = true
			nextStep = "Check SecretProvider credentials and access permissions."
		case err != nil:
			failure = materialUnavailable
			granularReason = "secret_provider_error"
			errMsg = err.Error()
			nextStep = "Check SecretProvider connectivity and status."
		default:
			bundle := result.Bundle
			err = rpc.PushMaterialBundle(ctx, bundle)
			clear(bundle.Env)
			clear(bundle.Files)
			if err != nil {
				failure = materialPushBlocked
				granularReason = "broker_material_push_blocked"
				errMsg = "broker rejected or failed to receive material push"
				nextStep = "Wait for broker material push to succeed, or check broker connectivity."
				break
			}
			d.mu.Lock()
			d.issued[binding.ID] = issuedMaterial{session: session, revision: revision, incarnation: binding.ResourceID,
				generation: bundle.MaterialGeneration, issuedAt: bundle.IssuedAt, freshUntil: bundle.FreshUntil}
			delete(d.retry, binding.ID)
			d.mu.Unlock()
		}
		if failure != "" {
			d.mu.Lock()
			delay := min(deliveryRetryBase<<min(retry.attempts, 8), deliveryRetryMax)
			d.retry[binding.ID] = deliveryRetry{
				after:          now.Add(delay),
				attempts:       retry.attempts + 1,
				reason:         failure,
				granularReason: granularReason,
				errMsg:         errMsg,
				actionable:     actionable,
				nextStep:       nextStep,
			}
			d.mu.Unlock()
			reason = worseDelivery(reason, failure)
		}
	}
	if d.retention != nil {
		d.retention.retain(d.lane, active)
	} else {
		d.authority.RetainBindings(active)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for id := range d.retry {
		if !active[id] {
			delete(d.retry, id)
		}
	}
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

// renew keeps the material of the last delivered policy fresh while a newer
// policy is not acknowledged yet. Material must not expire because an
// unrelated binding, a pending source revision or the journal holds the
// policy back. The broker refuses a push for a policy it no longer has.
func (d *materialDelivery) renew(ctx context.Context, rpc *brokercontrol.Client) (journal.Digest, string) {
	d.mu.Lock()
	last := d.last
	d.mu.Unlock()
	if last == nil {
		return "", ""
	}
	return d.deliver(ctx, rpc, last.protected, last.revision, last.bindings)
}

// worseDelivery orders outstanding reasons: a denial outranks an outage,
// which outranks a blocked push.
func worseDelivery(current, next string) string {
	rank := func(reason string) int {
		switch reason {
		case materialPushBlocked:
			return 1
		case materialUnavailable:
			return 2
		case materialDenied:
			return 3
		default:
			return 0
		}
	}
	if rank(next) > rank(current) {
		return next
	}
	return current
}

// forget drops what was issued for a binding; a start is no longer admitted.
func (d *materialDelivery) forget(binding string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.issued, binding)
}

// confirm is the native dispatch fence: the broker must hold, for its current
// session and the acknowledged policy, exactly the generation issued for this
// incarnation, and it must still be fresh.
func (d *materialDelivery) confirm(ctx context.Context, rpc *brokercontrol.Client, revision policy.Revision, binding policy.Binding) error {
	issued, known := d.issuedFor(revision, binding)
	if !known {
		d.mu.Lock()
		retry, hasRetry := d.retry[binding.ID]
		d.mu.Unlock()
		if hasRetry && retry.granularReason != "" {
			return &bindingError{
				reason:     retry.granularReason,
				detail:     formatPolicyBindingContext(binding, "", retry.errMsg),
				actionable: retry.actionable,
				nextStep:   retry.nextStep,
			}
		}
		return &bindingError{
			reason:   "secret_material_pending",
			detail:   formatPolicyBindingContext(binding, "", "secret material has not been delivered yet"),
			nextStep: "Wait for secret material delivery from the authority.",
		}
	}
	status, err := rpc.GetStatus(ctx)
	if err != nil {
		return &bindingError{
			reason:   "broker_material_unconfirmed",
			detail:   formatPolicyBindingContext(binding, "", "unable to query broker status"),
			nextStep: "Wait for the member broker to respond.",
		}
	}
	_, err = issued.observe(status, rpc.Scope(), binding, d.now())
	return err
}

func (d *materialDelivery) issuedFor(revision policy.Revision, binding policy.Binding) (issuedMaterial, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	issued, known := d.issued[binding.ID]
	return issued, known && issued.revision == revision && issued.incarnation == binding.ResourceID
}

func (m issuedMaterial) observe(status *pb.BrokerStatus, scope brokercontrol.Scope,
	binding policy.Binding, now time.Time,
) (brokercontrol.MaterialReadiness, error) {
	readiness, err := brokercontrol.ConfirmMaterial(status, scope, m.revision, m.session, binding.ID,
		m.incarnation, m.generation, now, brokerAckMaxAge)
	if err != nil {
		return brokercontrol.MaterialReadiness{}, &bindingError{
			reason:   "broker_material_unconfirmed",
			detail:   formatPolicyBindingContext(binding, "", "broker has not confirmed resident secret material"),
			nextStep: "Wait for the member broker to confirm the delivered secret generation.",
		}
	}
	return readiness, nil
}
