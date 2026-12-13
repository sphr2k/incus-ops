package brokercontrol

import (
	"context"
	"errors"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/google/uuid"
	pb "github.com/sphr2k/incus-ops/internal/brokercontrol/wire/v1"
	"github.com/sphr2k/incus-ops/internal/brokercontrol/wire/v1/controlpbconnect"
	"github.com/sphr2k/incus-ops/internal/policy"
)

const maxWatchers = 8

// StatusHub owns immutable snapshots, not policy authority. A watch is a
// level-triggered observation: slow readers can skip intermediate snapshots.
type StatusHub struct {
	mu               sync.Mutex
	scope            Scope
	current          *pb.BrokerStatus
	changed          chan struct{}
	watchers         chan struct{}
	lastNotification time.Time
}

func NewStatusHub(session uuid.UUID) *StatusHub {
	return NewScopedStatusHub(session, Scope{})
}

func NewScopedStatusHub(session uuid.UUID, scope Scope) *StatusHub {
	return &StatusHub{
		scope:    scope,
		current:  &pb.BrokerStatus{Session: session.String(), Scope: scope.Proto()},
		changed:  make(chan struct{}),
		watchers: make(chan struct{}, maxWatchers),
	}
}

func (h *StatusHub) Scope() Scope {
	return h.scope
}

func (h *StatusHub) Publish(session uuid.UUID, accepted policy.Revision, ack policy.Ack, report policy.RefreshReport, armed map[string]uuid.UUID, now time.Time) {
	h.PublishWithMaterial(session, accepted, ack, report, armed, nil, now)
}

func (h *StatusHub) PublishWithMaterial(session uuid.UUID, accepted policy.Revision, ack policy.Ack, report policy.RefreshReport, armed map[string]uuid.UUID, material map[string]MaterialReadiness, now time.Time) {
	next := &pb.BrokerStatus{
		Session:            session.String(),
		Accepted:           Revision(accepted),
		ObservedAtUnixNano: now.UnixNano(),
		Scope:              h.scope.Proto(),
	}
	if ack.Current(accepted, now, 20*time.Second) {
		next.Active = Revision(ack.Revision)
		next.Ready = true
		next.ReadyBindings = append([]string(nil), ack.Ready...)
		if len(material) > 0 {
			next.Material = make(map[string]*pb.MaterialStatus, len(material))
			for id, m := range material {
				next.Material[id] = materialStatusProto(m)
			}
		}
		if report.Session == session && report.Current(accepted, now, 20*time.Second) {
			next.Refresh = make(map[string]*pb.RefreshResult, len(report.Results))
			for id, result := range report.Results {
				next.Refresh[id] = &pb.RefreshResult{
					Startup: optionalUUID(result.Startup), Event: optionalUUID(result.Event),
					State: refreshState(result.State), CheckedAtUnixNano: optionalTime(result.CheckedAt), ArmedStartup: optionalUUID(armed[id]),
					RestartChanged:           result.State == policy.RefreshChanged && result.Restart,
					LiveChanged:              result.State == policy.RefreshChanged && result.Live,
					RestartAppliedGeneration: result.Generations.RestartApplied, RestartPublishedGeneration: result.Generations.RestartPublished,
					LiveAppliedGeneration: result.Generations.LiveApplied, LivePublishedGeneration: result.Generations.LivePublished,
					AppliedCertificates:        certificateGenerationsProto(result.AppliedCertificates),
					StartupConfirmedAtUnixNano: optionalTime(result.StartupConfirmedAt),
				}
			}
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	// Do not let idempotent ApplyPolicy calls trigger an endless watch/apply
	// feedback loop. Keep the latest observation available to unary reads.
	before := proto.CloneOf(h.current)
	before.ObservedAtUnixNano = next.ObservedAtUnixNano
	notify := !proto.Equal(before, next) || now.Sub(h.lastNotification) >= 8*time.Second
	h.current = next
	if notify {
		h.lastNotification = now
		close(h.changed)
		h.changed = make(chan struct{})
	}
}

func Revision(r policy.Revision) *pb.Revision {
	if !r.Valid() {
		return nil
	}
	return &pb.Revision{Epoch: r.Epoch.String(), Generation: r.Generation, Hash: r.Hash}
}

func optionalUUID(id uuid.UUID) string {
	if id == uuid.Nil {
		return ""
	}
	return id.String()
}

func optionalTime(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
}

func refreshState(state string) pb.RefreshState {
	switch state {
	case policy.RefreshUnconfirmed:
		return pb.RefreshState_REFRESH_STATE_UNCONFIRMED
	case policy.RefreshUnavailable:
		return pb.RefreshState_REFRESH_STATE_UNAVAILABLE
	case policy.RefreshUnchanged:
		return pb.RefreshState_REFRESH_STATE_UNCHANGED
	case policy.RefreshChanged:
		return pb.RefreshState_REFRESH_STATE_CHANGED
	default:
		return pb.RefreshState_REFRESH_STATE_UNSPECIFIED
	}
}

func (h *StatusHub) snapshot() (*pb.BrokerStatus, <-chan struct{}) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return proto.CloneOf(h.current), h.changed
}

func (h *StatusHub) GetStatus(_ context.Context, req *pb.StatusRequest) (*pb.BrokerStatus, error) {
	if h.scope.Valid() && !h.scope.Matches(req.GetScope()) {
		return nil, connect.NewError(connect.CodePermissionDenied, "broker scope mismatch")
	}
	snapshot, _ := h.snapshot()
	return snapshot, nil
}

func (h *StatusHub) WatchStatus(ctx context.Context, req *pb.StatusRequest, stream controlpbconnect.BrokerControlWatchStatusServerStream) error {
	if h.scope.Valid() && !h.scope.Matches(req.GetScope()) {
		return connect.NewError(connect.CodePermissionDenied, "broker scope mismatch")
	}
	select {
	case h.watchers <- struct{}{}:
		defer func() { <-h.watchers }()
	default:
		return connect.NewError(connect.CodeResourceExhausted, "broker watch limit reached")
	}
	for ctx.Err() == nil {
		snapshot, changed := h.snapshot()
		if err := stream.Send(snapshot); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
		}
	}
	return ctx.Err()
}

var ErrInvalidStatus = errors.New("invalid or stale broker status")

// AckRejection carries safe diagnostics for a rejected broker observation.
type AckRejection struct {
	Reason     string
	ClockAhead time.Duration
}

func (e AckRejection) Error() string { return ErrInvalidStatus.Error() + ": " + e.Reason }
func (e AckRejection) Unwrap() error { return ErrInvalidStatus }

// Ack validates the observed revision and freshness before translating to the
// existing power-gating contract. The caller must still check its binding.
func Ack(status *pb.BrokerStatus, expected policy.Revision, now time.Time, maxAge time.Duration) (policy.Ack, error) {
	switch {
	case status == nil:
		return policy.Ack{}, AckRejection{Reason: "empty_status"}
	case !status.Ready || status.Active == nil || status.Accepted == nil:
		return policy.Ack{}, AckRejection{Reason: "policy_not_ready"}
	case !expected.Valid() || !proto.Equal(status.Active, Revision(expected)) || !proto.Equal(status.Accepted, status.Active):
		return policy.Ack{}, AckRejection{Reason: "policy_revision_mismatch"}
	}
	session, err := uuid.Parse(status.Session)
	if err != nil || session == uuid.Nil {
		return policy.Ack{}, AckRejection{Reason: "invalid_session"}
	}
	ack := policy.Ack{Version: policy.Version, Revision: expected, Ready: append([]string{}, status.ReadyBindings...), RefreshedAt: time.Unix(0, status.ObservedAtUnixNano)}
	seen := make(map[string]bool, len(ack.Ready))
	for _, id := range ack.Ready {
		if !policy.ValidBindingID(id) || seen[id] {
			return policy.Ack{}, AckRejection{Reason: "invalid_binding_inventory"}
		}
		seen[id] = true
	}
	if !ack.Current(expected, now, maxAge) {
		switch {
		case ack.RefreshedAt.After(now):
			return policy.Ack{}, AckRejection{Reason: "status_from_future", ClockAhead: ack.RefreshedAt.Sub(now)}
		case maxAge <= 0 || now.Sub(ack.RefreshedAt) > maxAge:
			return policy.Ack{}, AckRejection{Reason: "status_stale"}
		default:
			return policy.Ack{}, AckRejection{Reason: "invalid_acknowledgement"}
		}
	}
	return ack, nil
}

// ScopedAck validates both the deployment/member scope and the policy revision.
func ScopedAck(status *pb.BrokerStatus, scope Scope, expected policy.Revision, now time.Time, maxAge time.Duration) (policy.Ack, error) {
	if !scope.Valid() || !scope.Matches(status.GetScope()) {
		return policy.Ack{}, AckRejection{Reason: "scope_mismatch"}
	}
	return Ack(status, expected, now, maxAge)
}

// Current validates a complete live observation within the configured epoch.
func Current(status *pb.BrokerStatus, epoch uuid.UUID, now time.Time, maxAge time.Duration) (policy.Ack, uuid.UUID, error) {
	if status == nil || status.Accepted == nil || epoch == uuid.Nil || status.Accepted.Epoch != epoch.String() {
		return policy.Ack{}, uuid.Nil, ErrInvalidStatus
	}
	revision := policy.Revision{Epoch: epoch, Generation: status.Accepted.Generation, Hash: status.Accepted.Hash}
	ack, err := Ack(status, revision, now, maxAge)
	session, parseErr := uuid.Parse(status.Session)
	if err != nil || parseErr != nil || session == uuid.Nil {
		return policy.Ack{}, uuid.Nil, ErrInvalidStatus
	}
	return ack, session, nil
}

// ScopedCurrent validates a complete live observation within the configured
// deployment, member enrollment, and policy epoch.
func ScopedCurrent(status *pb.BrokerStatus, scope Scope, epoch uuid.UUID, now time.Time, maxAge time.Duration) (policy.Ack, uuid.UUID, error) {
	if !scope.Valid() || !scope.Matches(status.GetScope()) {
		return policy.Ack{}, uuid.Nil, ErrInvalidStatus
	}
	return Current(status, epoch, now, maxAge)
}
