package incusapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/lxc/incus/v7/shared/api"
)

func TestSubscribeLifecycle(t *testing.T) {
	for _, test := range []struct {
		name      string
		burstSize int
		peerClose bool
		wantError error
	}{
		{name: "event routing and context cancellation", burstSize: 1, wantError: context.Canceled},
		{name: "server disconnect", peerClose: true},
		{name: "queue overflow", burstSize: 16},
	} {
		t.Run(test.name, func(t *testing.T) {
			send := make(chan struct{})
			closed := make(chan struct{})
			client := connectTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/1.0" {
					replyServer(w)
					return
				}
				if r.URL.Path != "/1.0/events" || r.URL.Query().Get("type") != api.EventTypeLifecycle {
					t.Errorf("unexpected event request: %s", r.URL)
					replyError(w, http.StatusBadRequest)
					return
				}
				serveEvents(t, w, r, send, closed, test.burstSize, test.peerClose)
			})

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			sub, err := client.Subscribe(ctx, 1)
			if err != nil {
				t.Fatal(err)
			}
			close(send)
			if test.wantError == context.Canceled {
				select {
				case event, open := <-sub.Events:
					if !open || event.Type != api.EventTypeLifecycle || event.Project != testProject ||
						string(event.Metadata) != `{"action":"instance-renamed","source":"/1.0/instances/service"}` {
						t.Fatalf("unexpected lifecycle event %+v", event)
					}
				case <-ctx.Done():
					t.Fatal("did not receive lifecycle event")
				}
				cancel()
			}
			finished := make(chan error, 1)
			go func() { finished <- sub.Wait() }()
			select {
			case err := <-finished:
				switch {
				case test.wantError != nil:
					if !errors.Is(err, test.wantError) {
						t.Fatalf("Wait returned %v, want %v", err, test.wantError)
					}
				case test.peerClose:
					var closeError *websocket.CloseError
					if !errors.As(err, &closeError) {
						t.Fatalf("Wait after peer disconnect returned %v", err)
					}
				default:
					if err == nil || errors.Is(err, context.DeadlineExceeded) {
						t.Fatalf("Wait after overflow returned %v", err)
					}
				}
			case <-time.After(5 * time.Second):
				t.Fatal("subscription did not stop")
			}
			select {
			case <-closed:
			case <-time.After(5 * time.Second):
				t.Fatal("server WebSocket was not closed")
			}
		})
	}
}

func serveEvents(t *testing.T, w http.ResponseWriter, r *http.Request, send <-chan struct{}, closed chan<- struct{}, burstSize int, peerClose bool) {
	t.Helper()
	upgrader := websocket.Upgrader{}
	ws, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		t.Errorf("upgrade: %v", err)
		return
	}
	defer close(closed)
	defer func() { _ = ws.Close() }()
	select {
	case <-send:
	case <-r.Context().Done():
		return
	}
	if peerClose {
		_ = ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseGoingAway, "simulated disconnect"), time.Now().Add(time.Second))
		return
	}
	if err := ws.WriteJSON(api.Event{Type: api.EventTypeLogging}); err != nil {
		t.Errorf("send non-lifecycle event: %v", err)
		return
	}
	for range burstSize {
		err := ws.WriteJSON(api.Event{
			Type: api.EventTypeLifecycle, Project: testProject,
			Metadata: json.RawMessage(`{"action":"instance-renamed","source":"/1.0/instances/service"}`),
		})
		if err != nil {
			// Overflow may close the socket before the burst completes.
			if burstSize == 1 {
				t.Errorf("send lifecycle event: %v", err)
			}
			return
		}
	}
	_ = ws.SetReadDeadline(time.Now().Add(10 * time.Second))
	_, _, _ = ws.ReadMessage()
}
