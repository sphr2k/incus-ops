package broker

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"os"
	"time"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/policy"
)

type bindingRefresh struct {
	interval  time.Duration
	session   uuid.UUID
	control   *os.Root
	intent    policy.StartupIntent
	claim     uuid.UUID
	created   time.Time
	pending   *startupReceipt
	startup   uuid.UUID
	baseline  [sha256.Size]byte
	next      time.Time
	fetching  bool
	result    policy.RefreshResult
	candidate policy.Resolution
}

type startupReceipt struct {
	startup, receipt uuid.UUID
	digest           [sha256.Size]byte
}

func (b *Binding) configureRefresh(interval time.Duration, session uuid.UUID, control *os.Root) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if interval <= 0 {
		b.refresh = nil
		return
	}
	if b.refresh == nil {
		b.refresh = &bindingRefresh{session: session, control: control, created: time.Now()}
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
	intent, err := f.readIntent(b.id)
	if err != nil || !intent.Active(f.session, time.Now()) || intent.IssuedAt.Before(f.created) || intent.ID == f.startup {
		return nil
	}
	return &startupReceipt{startup: intent.ID, receipt: uuid.New(), digest: refreshDigest(values)}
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
	intent, err := f.readIntent(b.id)
	if err != nil || !intent.Active(f.session, now) || intent.IssuedAt.Before(f.created) || intent.ID == f.startup || intent.Consumed != f.result.Event {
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
	intent, err := f.readIntent(b.id)
	if err != nil || !intent.Active(f.session, now) || intent.ID != f.pending.startup {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	f.startup, f.baseline = f.pending.startup, f.pending.digest
	f.pending = nil
	f.candidate = policy.Resolution{}
	f.next = now.Add(f.interval)
	f.result = policy.RefreshResult{Startup: f.startup, State: policy.RefreshUnchanged}
	w.WriteHeader(http.StatusNoContent)
}

func refreshDigest(values policy.Resolution) [sha256.Size]byte {
	// Compare exactly the rendered workload outputs, independent of wire metadata.
	data, _ := json.Marshal([2]map[string]string{values.Env, values.Files})
	defer clear(data)
	return sha256.Sum256(data)
}

func (b *Binding) refreshRound(round time.Time) (policy.RefreshResult, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	f := b.refresh
	if f == nil {
		return policy.RefreshResult{}, false
	}
	if f.result.State == policy.RefreshChanged && !f.result.Fresh(round) {
		f.candidate = policy.Resolution{}
	}
	intent, err := f.readIntent(b.id)
	if f.startup == uuid.Nil || err != nil || intent.Session != f.session || intent.ID != f.startup {
		return policy.RefreshResult{State: policy.RefreshUnconfirmed}, true
	}
	if f.result.State == policy.RefreshChanged && f.result.Event == intent.Consumed && f.result.Fresh(round) {
		return f.result, true
	}
	if !round.Before(f.next) && !f.fetching && acquire(b.resolver.slots) {
		if b.resolver.limiter.Allow() {
			f.fetching = true
			f.next = round.Add(f.interval)
			go b.refreshOutputs(f, f.startup, round)
		} else {
			<-b.resolver.slots
		}
	}
	return f.result, true
}

func (b *Binding) refreshOutputs(f *bindingRefresh, startup uuid.UUID, round time.Time) {
	defer func() { <-b.resolver.slots }()
	ctx, cancel := context.WithTimeout(b.lifetime, resolveTimeout)
	defer cancel()
	values, err := b.resolve(ctx, round)
	b.mu.Lock()
	defer b.mu.Unlock()
	f.fetching = false
	if b.refresh != f || startup != f.startup || b.lifetime.Err() != nil {
		return
	}
	now := time.Now()
	if f.result.State == policy.RefreshChanged && f.result.Fresh(now) {
		intent, err := f.readIntent(b.id)
		if err == nil && intent.Session == f.session && intent.Consumed == f.result.Event {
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
	case refreshDigest(values) != f.baseline:
		result.State, result.Event = policy.RefreshChanged, uuid.New()
		f.candidate = values
	}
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

func (f *bindingRefresh) readIntent(id string) (policy.StartupIntent, error) {
	if f.control != nil {
		return policy.ReadStartup(f.control, id)
	}
	if f.intent.ID == uuid.Nil {
		return policy.StartupIntent{}, policy.ErrMalformed
	}
	return f.intent, nil
}

func (b *Binding) claimRefresh(startup, event, claim uuid.UUID, now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	f := b.refresh
	if f == nil || f.control != nil || b.lifetime.Err() != nil || startup == uuid.Nil || event == uuid.Nil || claim == uuid.Nil ||
		f.intent.Session != f.session || f.intent.ID != startup || f.startup != startup ||
		f.result.Startup != startup || f.result.State != policy.RefreshChanged || f.result.Event != event || !f.result.Fresh(now) {
		return false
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
	if f == nil || f.control != nil || b.lifetime.Err() != nil || startup == uuid.Nil {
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
