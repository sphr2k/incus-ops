package reconcile

import (
	"errors"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/policy"
)

// ErrStartPaced reports that a secret-bound start waits for the next attempt
// after an unconfirmed start.
var ErrStartPaced = errors.New("secret-bound start waits for the next attempt")

// maxStartWait caps the growing wait between unconfirmed starts.
const maxStartWait = 30 * time.Minute

// StartPacer paces the reconciler's own starts of one secret-bound instance.
// Every dispatched start arms a wait that doubles from the startup window; a
// confirmed startup resets it. The state lives in reconciler memory only, so a
// reconciler restart may cost one extra authorized start.
type StartPacer struct {
	mu        sync.Mutex
	wait      time.Duration
	notBefore time.Time
	session   uuid.UUID
	sessionAt time.Time
}

// Admit reports whether a start may be dispatched at now.
func (p *StartPacer) Admit(now time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return !now.Before(p.notBefore)
}

// Arm records a dispatched start and waits before the next one.
func (p *StartPacer) Arm(now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case p.wait == 0:
		p.wait = policy.StartupWindow
	case p.wait < maxStartWait/2:
		p.wait *= 2
	default:
		p.wait = maxStartWait
	}
	p.notBefore = now.Add(p.wait)
}

// Confirm resets the pacing after a confirmed startup of the current run.
func (p *StartPacer) Confirm() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.wait, p.notBefore = 0, time.Time{}
}

// ObserveSession returns when the broker session was first seen by this
// reconciler. A session the reconciler has not observed before starts now.
func (p *StartPacer) ObserveSession(session uuid.UUID, now time.Time) time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.sessionAt.IsZero() || p.session != session {
		p.session, p.sessionAt = session, now
	}
	return p.sessionAt
}
