package controlapi

import (
	"bytes"
	"context"
	"encoding/json"
	"sync"
	"time"
)

const (
	defaultEventCapacity = 512
	maxEventBytes        = 4 << 10
)

// Event is one sanitized reconcile event.
type Event struct {
	Sequence uint64
	Time     time.Time
	JSON     []byte
}

// Hub fans out sanitized reconcile events through a fixed ring buffer.
// Publishing never waits for a subscriber; a subscriber that falls behind
// learns how many events it missed.
type Hub struct {
	mu     sync.Mutex
	ring   []Event
	next   uint64 // sequence of the next event; sequences start at 1
	notify chan struct{}
	now    func() time.Time
}

// NewHub returns a hub that keeps the last capacity events.
func NewHub(capacity int) *Hub {
	if capacity <= 0 {
		capacity = defaultEventCapacity
	}
	return &Hub{ring: make([]Event, capacity), next: 1, notify: make(chan struct{}), now: time.Now}
}

// Publish records one JSON object. Oversized or invalid events are replaced
// by a marker, so the stream never carries unbounded or unparsable data.
func (h *Hub) Publish(event []byte) {
	event = bytes.TrimSpace(event)
	if len(event) == 0 {
		return
	}
	if len(event) > maxEventBytes || !json.Valid(event) || event[0] != '{' {
		event = []byte(`{"Kind":"event_omitted","Reason":"event_invalid_or_too_large"}`)
	}
	h.mu.Lock()
	h.ring[h.next%uint64(len(h.ring))] = Event{Sequence: h.next, Time: h.now().UTC(), JSON: bytes.Clone(event)}
	h.next++
	close(h.notify)
	h.notify = make(chan struct{})
	h.mu.Unlock()
}

// Write publishes newline-delimited JSON events, as json.Encoder writes them.
func (h *Hub) Write(p []byte) (int, error) {
	for line := range bytes.SplitSeq(p, []byte{'\n'}) {
		h.Publish(line)
	}
	return len(p), nil
}

// PublishValue encodes and publishes one event value.
func (h *Hub) PublishValue(value any) {
	data, err := json.Marshal(value)
	if err == nil {
		h.Publish(data)
	}
}

// read returns the buffered events after `after`, the number skipped because
// the ring overwrote them, and a channel closed by the next publish.
func (h *Hub) read(after uint64) ([]Event, uint64, chan struct{}) {
	h.mu.Lock()
	defer h.mu.Unlock()
	oldest := uint64(1)
	if h.next > uint64(len(h.ring)) {
		oldest = h.next - uint64(len(h.ring))
	}
	var dropped uint64
	if after+1 < oldest {
		dropped = oldest - after - 1
		after = oldest - 1
	}
	events := make([]Event, 0, h.next-after-1)
	for seq := after + 1; seq < h.next; seq++ {
		events = append(events, h.ring[seq%uint64(len(h.ring))])
	}
	return events, dropped, h.notify
}

// cursor returns the sequence `tail` events before the newest one.
func (h *Hub) cursor(tail uint64) uint64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	last := h.next - 1
	if tail > uint64(len(h.ring)) {
		tail = uint64(len(h.ring))
	}
	if tail >= last {
		return 0
	}
	return last - tail
}

// Watch replays up to tail buffered events and then follows new ones until
// ctx ends or send fails. send runs outside the hub lock.
func (h *Hub) Watch(ctx context.Context, tail uint64, follow bool, send func(Event, uint64) error) error {
	after := h.cursor(tail)
	for {
		events, dropped, notify := h.read(after)
		for i, event := range events {
			missed := uint64(0)
			if i == 0 {
				missed = dropped
			}
			if err := send(event, missed); err != nil {
				return err
			}
			after = event.Sequence
		}
		if !follow {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-notify:
		}
	}
}
