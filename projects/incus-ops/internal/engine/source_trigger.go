package engine

import (
	"context"
	"sync"
	"time"

	"github.com/sphr2k/incus-ops/internal/controlapi"
)

// minTriggerInterval rate-limits operator triggers. A trigger inside the
// interval joins the next requested poll instead of starting another.
const minTriggerInterval = 5 * time.Second

// sourceTrigger wakes the Git source controller for an immediate poll. The
// poll runs the same fetch, signature verification and acceptance as a
// periodic one; a trigger carries no manifests and bypasses no fence.
type sourceTrigger struct {
	wake chan struct{}

	mu        sync.Mutex
	requested uint64 // highest run ID handed out
	completed uint64 // highest run ID whose poll finished
	started   uint64 // run ID the current poll covers
	lastWake  time.Time
	last      controlapi.TriggerResult
	done      chan struct{}
	now       func() time.Time
}

func newSourceTrigger() *sourceTrigger {
	return &sourceTrigger{wake: make(chan struct{}, 1), done: make(chan struct{}), now: time.Now}
}

// request returns the run ID that will cover this trigger and whether it
// joined a poll another trigger already requested.
func (t *sourceTrigger) request() (uint64, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.requested > t.started {
		return t.requested, true
	}
	t.requested++
	now := t.now()
	if delay := minTriggerInterval - now.Sub(t.lastWake); delay > 0 {
		t.lastWake = now.Add(delay)
		time.AfterFunc(delay, t.signal)
	} else {
		t.lastWake = now
		t.signal()
	}
	return t.requested, false
}

func (t *sourceTrigger) signal() {
	select {
	case t.wake <- struct{}{}:
	default:
	}
}

// begin marks the start of a poll; it covers every run requested so far.
func (t *sourceTrigger) begin() {
	t.mu.Lock()
	t.started = t.requested
	t.mu.Unlock()
}

// finish records a completed poll and releases waiters.
func (t *sourceTrigger) finish(spec sourceSpec) {
	t.mu.Lock()
	t.completed = t.started
	t.last = controlapi.TriggerResult{
		RunID:             t.started,
		Completed:         true,
		SourceFresh:       spec.Fresh,
		ActiveRevision:    spec.Revision.Commit,
		CandidateRevision: spec.Candidate,
		Reason:            spec.Reason,
	}
	close(t.done)
	t.done = make(chan struct{})
	t.mu.Unlock()
}

// Trigger requests a poll and, when wait is set, blocks until a poll that
// started after the request has completed.
func (t *sourceTrigger) Trigger(ctx context.Context, wait bool) (controlapi.TriggerResult, error) {
	id, coalesced := t.request()
	if !wait {
		return controlapi.TriggerResult{RunID: id, Coalesced: coalesced}, nil
	}
	for {
		t.mu.Lock()
		done, completed, last := t.done, t.completed, t.last
		t.mu.Unlock()
		if completed >= id {
			last.RunID, last.Coalesced = id, coalesced
			return last, nil
		}
		select {
		case <-ctx.Done():
			return controlapi.TriggerResult{RunID: id, Coalesced: coalesced}, ctx.Err()
		case <-done:
		}
	}
}
