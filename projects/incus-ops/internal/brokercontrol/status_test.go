package brokercontrol

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/sphr2k/incus-ops/internal/policy"
)

func TestAckRejectsStaleAndInvalidStatus(t *testing.T) {
	now := time.Now()
	session := uuid.New()
	r := policy.Revision{Epoch: uuid.New(), Generation: 1, Hash: strings.Repeat("a", 64)}
	id := "b-" + strings.Repeat("a", 32)
	h := NewStatusHub(session)
	a := policy.Ack{Version: policy.Version, Revision: r, Ready: []string{id}, RefreshedAt: now}
	h.Publish(session, r, a, policy.RefreshReport{}, nil, now)
	status, _ := h.GetStatus(t.Context(), nil)
	if _, err := Ack(status, r, now, time.Second); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		now  time.Time
		want AckRejection
	}{
		{now.Add(2 * time.Second), AckRejection{Reason: "status_stale"}},
		{now.Add(-500 * time.Millisecond), AckRejection{Reason: "status_from_future", ClockAhead: 500 * time.Millisecond}},
	} {
		_, err := Ack(status, r, test.now, time.Second)
		var rejection AckRejection
		if !errors.Is(err, ErrInvalidStatus) || !errors.As(err, &rejection) || rejection != test.want {
			t.Fatalf("ACK rejection = %v (%+v), want %+v", err, rejection, test.want)
		}
	}
	status.ReadyBindings = []string{id, id}
	if _, err := Ack(status, r, now, time.Second); err == nil {
		t.Fatal("duplicate binding accepted")
	}
	status, _ = h.GetStatus(t.Context(), nil)
	if len(status.ReadyBindings) != 1 {
		t.Fatal("snapshot mutation escaped")
	}
	status.Session = uuid.Nil.String()
	if _, err := Ack(status, r, now, time.Second); err == nil {
		t.Fatal("invalid session accepted")
	}
}
