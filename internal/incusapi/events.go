package incusapi

import (
	"context"
	"errors"
	"fmt"

	incus "github.com/lxc/incus/v7/client"
	"github.com/lxc/incus/v7/shared/api"
)

// ErrEventOverflow means the subscriber's delivery queue filled up.
var ErrEventOverflow = errors.New("lifecycle event queue filled")

// Subscription delivers native lifecycle events on a bounded queue. After
// Events closes, Wait reports the failure (including queue overflow) or context
// cancellation. Start inventory only after Subscribe returns successfully.
type Subscription struct {
	Events <-chan api.Event
	done   chan struct{}
	err    error
}

// Subscribe uses a dedicated connection so cancellation closes the WebSocket
// even while REST reads are in flight. The caller cancels ctx to stop it.
func (c *Client) Subscribe(ctx context.Context, queueSize int) (*Subscription, error) {
	if queueSize <= 0 {
		return nil, errors.New("lifecycle event queue size must be positive")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	server, err := c.dial(ctx)
	if err != nil {
		return nil, err
	}
	listener, err := server.GetEventsByType([]string{api.EventTypeLifecycle})
	if err != nil {
		server.Disconnect()
		return nil, fmt.Errorf("subscribe to Incus lifecycle events: %w", err)
	}

	native := listener.AddChannel([]string{api.EventTypeLifecycle}, queueSize)
	events := make(chan api.Event, queueSize)
	sub := &Subscription{Events: events, done: make(chan struct{})}
	go func() {
		defer close(sub.done)
		defer close(events)
		defer server.Disconnect()
		defer listener.Disconnect()
		sub.err = forwardEvents(ctx, listener, native, events)
	}()
	return sub, nil
}

func forwardEvents(ctx context.Context, listener *incus.EventListener, native <-chan api.Event, events chan<- api.Event) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case event, open := <-native:
			if !open {
				// Detach under the client's listener lock before reading its
				// final error. The socket reader can no longer update it.
				listener.Disconnect()
				err := listener.Wait()
				// Incus 7.7 reports its own channel overflow as an untyped error.
				if err != nil && err.Error() == "Event channel is too far behind" {
					return ErrEventOverflow
				}
				return err
			}
			select {
			case events <- event:
			default:
				return ErrEventOverflow
			}
		}
	}
}

func (s *Subscription) Wait() error {
	<-s.done
	return s.err
}

// Done closes as soon as the subscription stops, even if Events still has buffered entries.
func (s *Subscription) Done() <-chan struct{} { return s.done }
