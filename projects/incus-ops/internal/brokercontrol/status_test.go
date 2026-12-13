package brokercontrol

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	pb "github.com/sphr2k/incus-ops/internal/brokercontrol/wire/v1"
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

func TestAuthenticatedBrokerObservationCapsOnlySmallClockLead(t *testing.T) {
	now := time.Now()
	revision := policy.Revision{Epoch: uuid.New(), Generation: 13, Hash: strings.Repeat("a", 64)}
	scope := Scope{Deployment: uuid.New(), Member: uuid.New()}
	session := uuid.New()
	for _, test := range []struct {
		name       string
		offset     time.Duration
		wantOffset time.Duration
		wantValid  bool
	}{
		{"observed OCI lead", 6 * time.Millisecond, 0, true},
		{"positive bound", maxAuthenticatedObservationLead, 0, true},
		{"excessive lead", maxAuthenticatedObservationLead + time.Nanosecond, maxAuthenticatedObservationLead + time.Nanosecond, false},
		{"recent observation", -time.Second, -time.Second, true},
		{"stale observation", -21 * time.Second, -21 * time.Second, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			status := &pb.BrokerStatus{Session: session.String(), Accepted: Revision(revision), Active: Revision(revision),
				Scope: scope.Proto(), Ready: true, ObservedAtUnixNano: now.Add(test.offset).UnixNano()}
			capAuthenticatedObservationLead(status, now)
			if got := status.GetObservedAtUnixNano(); got != now.Add(test.wantOffset).UnixNano() {
				t.Fatalf("observation clock offset = %s, want %s", time.Unix(0, got).Sub(now), test.wantOffset)
			}
			if _, err := ScopedAck(status, scope, revision, now, 20*time.Second); (err == nil) != test.wantValid {
				t.Fatalf("scoped ACK = %v, want valid %t", err, test.wantValid)
			}
		})
	}
}
