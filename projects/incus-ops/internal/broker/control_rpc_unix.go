//go:build linux || darwin

package broker

import (
	"context"
	"errors"
	"slices"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	"github.com/sphr2k/incus-ops/internal/brokercontrol"
	pb "github.com/sphr2k/incus-ops/internal/brokercontrol/wire/v1"
	"github.com/sphr2k/incus-ops/internal/policy"
)

type rpcControl struct {
	*brokercontrol.StatusHub
	s *service
}

func (s *service) reloadRPC() error {
	if s.fatal != nil {
		return s.fatal
	}
	if s.fenced || len(s.current.Policy) == 0 {
		return errPolicy
	}
	snapshot, err := policy.DecodeBundle(s.current.Policy)
	if err != nil || snapshot.Revision != s.current.Revision {
		_ = s.stopAll()
		return errHighWater
	}
	return s.applySnapshot(snapshot, s.current.Policy)
}

// Credential sockets authorize against the same active revision as control RPC.
func (s *service) activePolicy(revision policy.Revision) (policy.Snapshot, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fenced || s.fatal != nil || s.lastReloadErr != nil || s.current.Revision != revision ||
		len(s.listeners) != len(s.current.Bindings) {
		return policy.Snapshot{}, false
	}
	for _, listener := range s.listeners {
		if !listener.running() || listener.generation != s.current.Generation {
			return policy.Snapshot{}, false
		}
	}
	snapshot, err := policy.DecodeBundle(s.current.Policy)
	return snapshot, err == nil && snapshot.Revision == revision
}

func (s *service) rpcStatus() (policy.Ack, policy.RefreshReport, map[string]uuid.UUID, map[string]brokercontrol.MaterialReadiness) {
	if s.fenced || s.fatal != nil || !s.current.Valid() || len(s.listeners) != len(s.current.Bindings) {
		return policy.Ack{}, policy.RefreshReport{}, nil, nil
	}
	now := time.Now().UTC()
	ready := make([]string, 0, len(s.listeners))
	armed := make(map[string]uuid.UUID)
	material := make(map[string]brokercontrol.MaterialReadiness)
	report := policy.RefreshReport{Revision: s.current.Revision, Session: s.session, RefreshedAt: now, Results: make(map[string]policy.RefreshResult)}
	for id, listener := range s.listeners {
		if !listener.running() || listener.generation != s.current.Generation {
			return policy.Ack{}, policy.RefreshReport{}, nil, nil
		}
		ready = append(ready, id)
		if m, ok := listener.binding.materialReadiness(now); ok {
			material[id] = m
		}
		if result, enabled := listener.binding.refreshRound(now); enabled {
			report.Results[id] = result
			armed[id] = listener.binding.armedStartup()
		}
	}
	slices.Sort(ready)
	return policy.Ack{Version: policy.Version, Revision: s.current.Revision, Ready: ready, RefreshedAt: now}, report, armed, material
}

func (h *rpcControl) checkScope(raw *pb.Scope) error {
	if h.Scope().Valid() && !h.Scope().Matches(raw) {
		return connect.NewError(connect.CodePermissionDenied, "broker scope mismatch")
	}
	return nil
}

func (h *rpcControl) GetStatus(ctx context.Context, req *pb.StatusRequest) (*pb.BrokerStatus, error) {
	if err := h.checkScope(req.GetScope()); err != nil {
		return nil, err
	}
	h.s.mu.Lock()
	defer h.s.mu.Unlock()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	h.s.publishControl(h.StatusHub, h.s.lastReloadErr)
	return h.StatusHub.GetStatus(ctx, req)
}

func (h *rpcControl) ApplyPolicy(ctx context.Context, req *pb.PolicyRequest) (*pb.PolicyReceipt, error) {
	if err := h.checkScope(req.GetScope()); err != nil {
		return nil, err
	}
	s := h.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if s.fatal != nil {
		return nil, connect.NewError(connect.CodeUnavailable, "broker state unavailable")
	}
	snapshot, err := policy.DecodeBundle(req.GetCanonicalBundle())
	if err != nil || !proto.Equal(req.GetRevision(), brokercontrol.Revision(snapshot.Revision)) {
		s.fenced = true
		_ = s.reject()
		s.publishControl(h.StatusHub, errPolicy)
		return nil, connect.NewError(connect.CodeInvalidArgument, "invalid broker policy")
	}
	s.fenced = false
	err = s.applySnapshot(snapshot, req.CanonicalBundle)
	if errors.Is(err, errHighWater) {
		s.fatal = errHighWater
		_ = s.stopAll()
	} else if errors.Is(err, errPolicy) {
		s.fenced = true
	}
	s.publishControl(h.StatusHub, err)
	if s.fenced || s.fatal != nil || s.current.Revision != snapshot.Revision {
		return nil, connect.NewError(connect.CodeFailedPrecondition, "policy was not accepted")
	}
	// Listener failure does not roll back durable acceptance. The client
	// independently checks live active revision and readiness.
	return &pb.PolicyReceipt{Accepted: brokercontrol.Revision(s.current.Revision)}, nil
}

func (h *rpcControl) binding(revision *pb.Revision, session, id string) *Binding {
	s := h.s
	if s.fenced || s.fatal != nil || s.lastReloadErr != nil || len(s.listeners) != len(s.current.Bindings) || session != s.session.String() || !proto.Equal(revision, brokercontrol.Revision(s.current.Revision)) {
		return nil
	}
	live := s.listeners[id]
	if live == nil || !live.running() || live.generation != s.current.Generation {
		return nil
	}
	return live.binding
}

func parseID(raw string) uuid.UUID {
	id, err := uuid.Parse(raw)
	if err != nil {
		return uuid.Nil
	}
	return id
}

func (h *rpcControl) ClaimRefresh(ctx context.Context, req *pb.ClaimRequest) (*pb.ClaimReceipt, error) {
	if err := h.checkScope(req.GetScope()); err != nil {
		return nil, err
	}
	h.s.mu.Lock()
	defer h.s.mu.Unlock()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	b := h.binding(req.GetRevision(), req.GetSession(), req.GetBinding())
	if b == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, "binding not ready")
	}
	claimed := b.claimRefresh(parseID(req.Startup), parseID(req.Event), parseID(req.Claim), req.Applied, time.Now())
	return &pb.ClaimReceipt{Claimed: claimed}, nil
}

func (h *rpcControl) PrepareStartup(ctx context.Context, req *pb.StartupRequest) (*pb.StartupReceipt, error) {
	if err := h.checkScope(req.GetScope()); err != nil {
		return nil, err
	}
	h.s.mu.Lock()
	defer h.s.mu.Unlock()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	previous := parseID(req.GetPreviousStartup())
	if req.GetPreviousStartup() != "" && previous == uuid.Nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, "invalid previous startup")
	}
	b := h.binding(req.GetRevision(), req.GetSession(), req.GetBinding())
	if b == nil || !b.armStartup(previous, parseID(req.GetStartup()), time.Now()) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, "startup not authorized")
	}
	h.s.publishControl(h.StatusHub, nil)
	return &pb.StartupReceipt{Startup: req.Startup}, nil
}

// PushMaterial atomically installs a bounded, authorized workload material
// generation into RAM for the active binding on this broker.
func (h *rpcControl) PushMaterial(ctx context.Context, req *pb.PushMaterialRequest) (*pb.PushMaterialReceipt, error) {
	if err := h.checkScope(req.GetScope()); err != nil {
		return nil, err
	}
	h.s.mu.Lock()
	defer h.s.mu.Unlock()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	b := h.binding(req.GetRevision(), req.GetSession(), req.GetBinding())
	if b == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, "binding not ready for material push")
	}
	if err := b.installMaterial(req, b.nowTime()); err != nil {
		if errors.Is(err, errMaterialInvalid) {
			return nil, connect.NewError(connect.CodeInvalidArgument, "invalid workload material")
		}
		return nil, connect.NewError(connect.CodeFailedPrecondition, "workload material rejected")
	}
	h.s.publishControl(h.StatusHub, nil)
	return &pb.PushMaterialReceipt{
		Scope:              h.Scope().Proto(),
		Revision:           brokercontrol.Revision(h.s.current.Revision),
		Session:            h.s.session.String(),
		Binding:            req.GetBinding(),
		Incarnation:        req.GetIncarnation(),
		MaterialRevision:   req.GetMaterialRevision(),
		MaterialGeneration: req.GetMaterialGeneration(),
		Accepted:           true,
	}, nil
}
