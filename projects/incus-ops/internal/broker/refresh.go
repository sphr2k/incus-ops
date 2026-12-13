package broker

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"maps"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/policy"
)

type bindingRefresh struct {
	interval  time.Duration
	session   uuid.UUID
	intent    policy.StartupIntent
	claim     uuid.UUID
	created   time.Time
	pending   *startupReceipt
	startup   uuid.UUID
	baseline  scopeDigest
	next      time.Time
	fetching  bool
	result    policy.RefreshResult
	candidate policy.Resolution
	delivered *liveDelivery
	// observed is the last output fingerprint seen, by a startup or a check.
	// published counts its changes per scope; applied is what the workload
	// confirmed.
	observed            scopeDigest
	published, applied  scopeGeneration
	appliedCertificates policy.CertificateGenerations
	startupConfirmedAt  time.Time
}

type startupReceipt struct {
	startup, receipt uuid.UUID
	digest           scopeDigest
	certificates     policy.CertificateGenerations
}

func (b *Binding) configureRefresh(interval time.Duration, session uuid.UUID, confirmCertificates bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if interval <= 0 && !confirmCertificates {
		b.refresh = nil
		return
	}
	if b.refresh == nil {
		b.refresh = &bindingRefresh{session: session, created: time.Now()}
	}
	f := b.refresh
	if f.interval != interval {
		f.interval = interval
		f.next = time.Now().Add(interval)
	}
}

// startupReceipt is called while the binding lock protects the response.
// A workload can acknowledge a receipt only for a broker-armed startup.
func (b *Binding) startupReceipt(values policy.Resolution) *startupReceipt {
	f := b.refresh
	if f == nil {
		return nil
	}
	intent := f.intent
	if !intent.Active(f.session, time.Now()) || intent.IssuedAt.Before(f.created) || intent.ID == f.startup {
		return nil
	}
	return &startupReceipt{startup: intent.ID, receipt: uuid.New(), digest: b.scopeDigest(values), certificates: values.Certificates.Clone()}
}

// A journaled restart can reuse the freshly verified outputs for its
// authorized startup, even if the ordinary provider snapshot has since expired.
func (b *Binding) restartValues() (policy.Resolution, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	f := b.refresh
	now := time.Now()
	if f == nil || f.result.State != policy.RefreshChanged || !f.result.Fresh(now) {
		return policy.Resolution{}, false
	}
	intent := f.intent
	if !intent.Active(f.session, now) || intent.IssuedAt.Before(f.created) || intent.ID == f.startup || intent.Consumed != f.result.Event {
		return policy.Resolution{}, false
	}
	return f.candidate, true
}

func (b *Binding) confirmStartup(w http.ResponseWriter, r *http.Request) {
	receipt, err := uuid.Parse(r.Header.Get(policy.StartupHeader))
	if err != nil || receipt == uuid.Nil || !b.readRequest(w, r) {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	f := b.refresh
	if b.lifetime.Err() != nil || f == nil || f.pending == nil || receipt != f.pending.receipt {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	now := time.Now()
	intent := f.intent
	if !intent.Active(f.session, now) || intent.ID != f.pending.startup {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	f.startup, f.baseline = f.pending.startup, f.pending.digest
	f.observe(f.pending.digest)
	f.applied = f.published
	f.appliedCertificates = f.pending.certificates
	f.startupConfirmedAt = now
	f.pending = nil
	f.candidate = policy.Resolution{}
	f.next = now.Add(f.interval)
	f.result = policy.RefreshResult{Startup: f.startup, State: policy.RefreshUnchanged}
	w.WriteHeader(http.StatusNoContent)
}

// scopeDigest fingerprints the rendered workload outputs per activation
// scope, independent of wire metadata. Environment and every file that is not
// explicitly Live form the Restart scope.
type scopeDigest struct {
	restart, live [sha256.Size]byte
}

func (b *Binding) scopeDigest(values policy.Resolution) scopeDigest {
	restart, live := map[string]string{}, map[string]string{}
	for target, value := range values.Files {
		if b.fileActivations[target] == policy.ActivationLive {
			live[target] = value
		} else {
			restart[target] = value
		}
	}
	sum := func(parts ...map[string]string) [sha256.Size]byte {
		data, _ := json.Marshal(parts)
		defer clear(data)
		return sha256.Sum256(data)
	}
	return scopeDigest{restart: sum(values.Env, restart), live: sum(live)}
}

// liveDelivery remembers the Live outputs handed to the materializer for a
// claimed change until the reconciler reports them applied.
type liveDelivery struct {
	event        uuid.UUID
	digest       [sha256.Size]byte
	certificates map[string]string
}

// liveDelivered notes what the materializer received for a claimed Live
// change. Delivery is not application: the baseline moves only when the
// reconciler confirms the materializer succeeded. Materialization without a
// claimed Live change proves nothing. The binding lock must be held.
func (b *Binding) liveDelivered(delivered policy.Resolution, now time.Time) {
	f := b.refresh
	if f == nil || f.result.State != policy.RefreshChanged || !f.result.Live || !f.result.Fresh(now) ||
		f.intent.Session != f.session || f.intent.Consumed != f.result.Event {
		return
	}
	f.delivered = &liveDelivery{event: f.result.Event, digest: b.scopeDigest(delivered).live, certificates: maps.Clone(delivered.Certificates.Live)}
}

// liveApplied settles the Live scope of the claimed change. A Restart scope
// that still differs stays pending as a new, unclaimed change. The binding
// lock must be held.
func (f *bindingRefresh) liveApplied(event uuid.UUID, now time.Time) bool {
	if f.delivered == nil || f.delivered.event != event {
		return false
	}
	f.baseline.live = f.delivered.digest
	f.observe(scopeDigest{restart: f.observed.restart, live: f.delivered.digest})
	f.applied.live = f.published.live
	f.appliedCertificates.Live = f.delivered.certificates
	f.delivered = nil
	settled := policy.RefreshResult{Startup: f.startup, State: policy.RefreshUnchanged, CheckedAt: f.result.CheckedAt}
	if f.result.Restart {
		settled.State, settled.Restart, settled.Event = policy.RefreshChanged, true, uuid.New()
		// The candidate for the restart predates the Live outputs just
		// applied. Check again at the next round so the restart starts with
		// current values and fresh evidence.
		f.next = now
	} else {
		f.candidate = policy.Resolution{}
	}
	f.result = settled
	return true
}

// scopeGeneration counts output changes per activation scope.
type scopeGeneration struct {
	restart, live uint64
}

// observe advances the published generation of each scope whose outputs
// differ from the last ones seen.
func (f *bindingRefresh) observe(current scopeDigest) {
	if f.published.restart == 0 || current.restart != f.observed.restart {
		f.published.restart++
	}
	if f.published.live == 0 || current.live != f.observed.live {
		f.published.live++
	}
	f.observed = current
}

// reported is the current result with the generations behind it. A scope that
// does not differ from the baseline has its applied generation published,
// also when its outputs changed and changed back.
func (f *bindingRefresh) reported() policy.RefreshResult {
	result := f.result
	if result.Startup == uuid.Nil {
		return result
	}
	result.AppliedCertificates = f.appliedCertificates.Clone()
	result.StartupConfirmedAt = f.startupConfirmedAt
	result.Generations = policy.RefreshGenerations{
		RestartApplied: f.applied.restart, RestartPublished: f.applied.restart,
		LiveApplied: f.applied.live, LivePublished: f.applied.live,
	}
	if result.State == policy.RefreshChanged && result.Restart {
		result.Generations.RestartPublished = f.published.restart
	}
	if result.State == policy.RefreshChanged && result.Live {
		result.Generations.LivePublished = f.published.live
	}
	return result
}

func (b *Binding) refreshRound(round time.Time) (policy.RefreshResult, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	f := b.refresh
	if f == nil {
		return policy.RefreshResult{}, false
	}
	expired := f.result.State == policy.RefreshChanged && !f.result.Fresh(round)
	if expired {
		f.candidate = policy.Resolution{}
	}
	intent := f.intent
	if f.startup == uuid.Nil || intent.Session != f.session || intent.ID != f.startup {
		return policy.RefreshResult{State: policy.RefreshUnconfirmed}, true
	}
	if f.result.State == policy.RefreshChanged && f.result.Event == intent.Consumed && f.result.Fresh(round) {
		return f.reported(), true
	}
	// A member can miss a Live change's claim window while reconciling.
	// Recheck the material promptly to open a fresh event without reusing
	// stale authorization or replaying a Restart change.
	recheckLive := expired && f.result.Live && !f.result.Restart
	if f.interval > 0 && (recheckLive || !round.Before(f.next)) && !f.fetching && acquire(b.resolver.slots) {
		if b.resolver.limiter.Allow() {
			f.fetching = true
			f.next = round.Add(f.interval)
			go b.refreshOutputs(f, f.startup)
		} else {
			<-b.resolver.slots
		}
	}
	return f.reported(), true
}

func (b *Binding) refreshOutputs(f *bindingRefresh, startup uuid.UUID) {
	defer func() { <-b.resolver.slots }()
	ctx, cancel := context.WithTimeout(b.lifetime, resolveTimeout)
	defer cancel()
	values, handled, err := b.resolvePushed(false)
	if !handled {
		values, err = b.resolve(ctx)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	f.fetching = false
	if b.refresh != f || startup != f.startup || b.lifetime.Err() != nil {
		return
	}
	now := time.Now()
	if f.result.State == policy.RefreshChanged && f.result.Fresh(now) {
		intent := f.intent
		if intent.Session == f.session && intent.Consumed == f.result.Event {
			// A concurrent round may already be fetching when the
			// reconciler claims a change. Keep that event's startup payload.
			return
		}
	}
	result := policy.RefreshResult{Startup: startup, State: policy.RefreshUnchanged, CheckedAt: now.UTC()}
	f.candidate = policy.Resolution{}
	switch {
	case err != nil || ctx.Err() != nil || !b.canStartWith(values):
		result.State = policy.RefreshUnavailable
	default:
		current := b.scopeDigest(values)
		f.observe(current)
		result.Restart, result.Live = current.restart != f.baseline.restart, current.live != f.baseline.live
		if result.Restart || result.Live {
			result.State, result.Event = policy.RefreshChanged, uuid.New()
			f.candidate = values
		}
	}
	f.delivered = nil
	f.result = result
}

func (b *Binding) canStartWith(values policy.Resolution) bool {
	for name, value := range values.Env {
		if len(name)+1+len(value) >= policy.MaxExecString {
			return false
		}
	}
	for _, value := range values.Files {
		if len(value) >= policy.MaxExecString {
			return false
		}
	}
	body, err := b.encodeResolution(values)
	clear(body)
	return err == nil
}

// claimRefresh admits one claim per changed event. With applied set, the
// holder of that claim reports that the delivered Live outputs were applied.
func (b *Binding) claimRefresh(startup, event, claim uuid.UUID, applied bool, now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	f := b.refresh
	if f == nil || b.lifetime.Err() != nil || startup == uuid.Nil || event == uuid.Nil || claim == uuid.Nil ||
		f.intent.Session != f.session || f.intent.ID != startup || f.startup != startup ||
		f.result.Startup != startup || f.result.State != policy.RefreshChanged || f.result.Event != event || !f.result.Fresh(now) {
		return false
	}
	if applied {
		return f.intent.Consumed == event && f.claim == claim && f.liveApplied(event, now)
	}
	if f.intent.Consumed == event {
		return f.claim == claim
	}
	f.intent.Consumed = event
	f.claim = claim
	return true
}

func (b *Binding) armStartup(previous, startup uuid.UUID, now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	f := b.refresh
	if f == nil || b.lifetime.Err() != nil || startup == uuid.Nil {
		return false
	}
	if f.intent.ID == startup {
		return f.intent.Active(f.session, now)
	}
	if f.intent.ID != previous {
		return false
	}
	f.intent = policy.StartupIntent{Session: f.session, ID: startup, IssuedAt: now.UTC(), Consumed: f.intent.Consumed}
	return true
}

func (b *Binding) armedStartup() uuid.UUID {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.refresh == nil {
		return uuid.Nil
	}
	return b.refresh.intent.ID
}
