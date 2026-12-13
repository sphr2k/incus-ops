package controlapi

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	controlv1 "github.com/sphr2k/incus-ops/internal/controlapi/wire/v1"
	"github.com/sphr2k/incus-ops/internal/controlapi/wire/v1/controlv1connect"
	"github.com/sphr2k/incus-ops/internal/deploymentstatus"
	"github.com/sphr2k/incus-ops/internal/manifest"
)

const (
	maxRequestBytes     = 64 << 10
	maxResponseBytes    = deploymentstatus.MaxBytes + (64 << 10)
	maxConcurrentUnary  = 16
	maxConcurrentStream = 8
	maxStreamDuration   = time.Hour
	defaultJournalLimit = 256
	maxJournalLimit     = 2048
	triggerWaitTimeout  = 2 * time.Minute
)

// JournalRecord is the sanitized projection of one journal entry. It never
// carries markers, digests of native state or launch material.
type JournalRecord struct {
	Kind            string `json:"kind"`
	Name            string `json:"name"`
	Project         string `json:"project,omitempty"`
	Pool            string `json:"pool,omitempty"`
	Member          string `json:"member,omitempty"`
	State           string `json:"state"`
	Action          string `json:"action,omitempty"`
	Phase           string `json:"phase,omitempty"`
	Revision        string `json:"revision,omitempty"`
	SettledRevision string `json:"settledRevision,omitempty"`
	Retained        bool   `json:"retained,omitempty"`
}

// Journal record states.
const (
	JournalPending = "Pending"
	JournalApplied = "Applied"
	JournalRetired = "Retired"
)

// TriggerResult reports a requested source poll.
type TriggerResult struct {
	RunID             uint64
	Coalesced         bool
	Completed         bool
	SourceFresh       bool
	ActiveRevision    string
	CandidateRevision string
	Reason            string
}

// Backend is the reconciler state the API reads. Implementations must return
// already-sanitized data and must not block the reconcile loop.
type Backend interface {
	// Status returns the latest sampled deployment status document.
	Status() (deploymentstatus.Deployment, bool)
	// VerifyNative checks the exact rollout against the reconciler's own
	// native readback of the management roles.
	VerifyNative(ctx context.Context, status deploymentstatus.Deployment, revision, digest string) deploymentstatus.Condition
	Journal(ctx context.Context) ([]JournalRecord, error)
	Trigger(ctx context.Context, wait bool) (TriggerResult, error)
}

type principalKey struct{}

// PrincipalFrom returns the caller authenticated by the middleware.
func PrincipalFrom(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(principalKey{}).(Principal)
	return p, ok
}

// methodRoles is the complete authorization table. A procedure missing here
// is denied.
var methodRoles = map[string]Role{
	controlv1connect.ControlServiceGetStatusProcedure:        RoleReadonly,
	controlv1connect.ControlServiceListResourcesProcedure:    RoleReadonly,
	controlv1connect.ControlServiceGetResourceProcedure:      RoleReadonly,
	controlv1connect.ControlServiceListJournalProcedure:      RoleReadonly,
	controlv1connect.ControlServiceWatchEventsProcedure:      RoleReadonly,
	controlv1connect.ControlServiceTriggerReconcileProcedure: RoleAdmin,
}

// Service implements ControlService over a Backend and an event Hub.
type Service struct {
	backend Backend
	events  *Hub
	audit   func(map[string]any)
	now     func() time.Time
}

// NewService builds the RPC implementation. audit may be nil.
func NewService(backend Backend, events *Hub, audit func(map[string]any)) *Service {
	if audit == nil {
		audit = func(map[string]any) {}
	}
	return &Service{backend: backend, events: events, audit: audit, now: time.Now}
}

func require(ctx context.Context, role Role) error {
	p, ok := PrincipalFrom(ctx)
	if !ok {
		return connect.NewError(connect.CodeUnauthenticated, "authentication required")
	}
	if p.Role < role {
		return connect.NewError(connect.CodePermissionDenied, "role "+p.Role.String()+" may not call this method")
	}
	return nil
}

func (s *Service) status() (deploymentstatus.Deployment, error) {
	status, ok := s.backend.Status()
	if !ok {
		return deploymentstatus.Deployment{}, connect.NewError(connect.CodeUnavailable, "deployment status is not sampled yet")
	}
	return status, nil
}

func encodeStatus(status deploymentstatus.Deployment) ([]byte, error) {
	// The reader evaluates freshness and convergence itself.
	status = status.WithCurrentCertificateEvidence(time.Now())
	status.Overall, status.Verification = nil, nil
	if status.Resources == nil {
		status.Resources = []deploymentstatus.Resource{}
	}
	data, err := json.Marshal(status)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, "deployment status could not be encoded")
	}
	return data, nil
}

func (s *Service) GetStatus(ctx context.Context, req *controlv1.GetStatusRequest) (*controlv1.GetStatusResponse, error) {
	if err := require(ctx, RoleReadonly); err != nil {
		return nil, err
	}
	strict := req.GetExpectRevision() != "" || req.GetExpectDigest() != ""
	if strict && (!deploymentstatus.ValidCommit(req.GetExpectRevision()) || !deploymentstatus.ValidDigest(req.GetExpectDigest())) {
		return nil, connect.NewError(connect.CodeInvalidArgument, "expect_revision needs a 40-character commit and expect_digest a sha256 digest")
	}
	status, err := s.status()
	if err != nil {
		return nil, err
	}
	data, err := encodeStatus(status)
	if err != nil {
		return nil, err
	}
	resp := &controlv1.GetStatusResponse{DeploymentJson: data}
	if strict {
		check := s.backend.VerifyNative(ctx, status, req.GetExpectRevision(), req.GetExpectDigest())
		resp.NativeVerification = &controlv1.Condition{State: check.State, Reason: check.Reason}
	}
	return resp, nil
}

func selector(kind, name, pool string) error {
	for _, value := range []string{kind, name, pool} {
		if len(value) > 128 || strings.ContainsAny(value, "\x00\r\n") {
			return connect.NewError(connect.CodeInvalidArgument, "invalid resource selector")
		}
	}
	return nil
}

func (s *Service) ListResources(ctx context.Context, req *controlv1.ListResourcesRequest) (*controlv1.ListResourcesResponse, error) {
	if err := require(ctx, RoleReadonly); err != nil {
		return nil, err
	}
	if err := selector(req.GetKind(), req.GetName(), req.GetPool()); err != nil {
		return nil, err
	}
	status, err := s.status()
	if err != nil {
		return nil, err
	}
	scope := deploymentstatus.Scope{IncludeRetained: req.GetIncludeRetained(), IncludeHistory: req.GetIncludeHistory()}
	status.Resources = deploymentstatus.Select(scope.Filter(status.Resources), req.GetKind(), req.GetName(), req.GetPool())
	data, err := encodeStatus(status)
	if err != nil {
		return nil, err
	}
	return &controlv1.ListResourcesResponse{DeploymentJson: data}, nil
}

func (s *Service) GetResource(ctx context.Context, req *controlv1.GetResourceRequest) (*controlv1.GetResourceResponse, error) {
	if err := require(ctx, RoleReadonly); err != nil {
		return nil, err
	}
	if req.GetKind() == "" || req.GetName() == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "kind and name are required")
	}
	if err := selector(req.GetKind(), req.GetName(), req.GetPool()); err != nil {
		return nil, err
	}
	status, err := s.status()
	if err != nil {
		return nil, err
	}
	selected := deploymentstatus.Select(status.Resources, req.GetKind(), req.GetName(), req.GetPool())
	switch len(selected) {
	case 0:
		return nil, connect.NewError(connect.CodeNotFound, req.GetKind()+" "+req.GetName()+" not found")
	case 1:
	default:
		return nil, connect.NewError(connect.CodeInvalidArgument, "resource selector is ambiguous; set pool")
	}
	status.Resources = selected
	data, err := encodeStatus(status)
	if err != nil {
		return nil, err
	}
	return &controlv1.GetResourceResponse{DeploymentJson: data}, nil
}

func (s *Service) ListJournal(ctx context.Context, req *controlv1.ListJournalRequest) (*controlv1.ListJournalResponse, error) {
	if err := require(ctx, RoleReadonly); err != nil {
		return nil, err
	}
	limit := int(req.GetLimit())
	if limit <= 0 {
		limit = defaultJournalLimit
	}
	limit = min(limit, maxJournalLimit)
	records, err := s.backend.Journal(ctx)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, "journal is unavailable")
	}
	selected := make([]JournalRecord, 0)
	var pending uint32
	truncated := false
	for _, record := range records {
		if record.State == JournalPending {
			pending++
		} else if !req.GetIncludeHistory() {
			continue
		}
		if len(selected) == limit {
			truncated = true
			continue
		}
		selected = append(selected, record)
	}
	data, err := json.Marshal(selected)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, "journal could not be encoded")
	}
	return &controlv1.ListJournalResponse{EntriesJson: data, Pending: pending, Truncated: truncated}, nil
}

func (s *Service) WatchEvents(ctx context.Context, req *controlv1.WatchEventsRequest, stream controlv1connect.ControlServiceWatchEventsServerStream) error {
	if err := require(ctx, RoleReadonly); err != nil {
		return err
	}
	if s.events == nil {
		return connect.NewError(connect.CodeUnavailable, "event stream is unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, maxStreamDuration)
	defer cancel()
	if err := stream.SendHeaders(); err != nil {
		return err
	}
	return s.events.Watch(ctx, uint64(req.GetTail()), !req.GetNoFollow(), func(event Event, dropped uint64) error {
		return stream.Send(&controlv1.WatchEventsResponse{
			Sequence:     event.Sequence,
			TimeUnixNano: event.Time.UnixNano(),
			EventJson:    event.JSON,
			Dropped:      dropped,
		})
	})
}

func (s *Service) TriggerReconcile(ctx context.Context, req *controlv1.TriggerReconcileRequest) (*controlv1.TriggerReconcileResponse, error) {
	if err := require(ctx, RoleAdmin); err != nil {
		return nil, err
	}
	p, _ := PrincipalFrom(ctx)
	if req.GetWait() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, triggerWaitTimeout)
		defer cancel()
	}
	result, err := s.backend.Trigger(ctx, req.GetWait())
	s.audit(map[string]any{"Kind": "audit", "Method": "TriggerReconcile", "Auth": p.Method, "Rule": p.Rule,
		"Subject": p.Subject, "Role": p.Role.String(), "RunID": result.RunID, "Outcome": outcome(err)})
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, connect.NewError(connect.CodeDeadlineExceeded, "triggered reconcile did not complete in time")
		}
		return nil, connect.NewError(connect.CodeUnavailable, "reconcile trigger is unavailable")
	}
	return &controlv1.TriggerReconcileResponse{
		RunId:             result.RunID,
		Coalesced:         result.Coalesced,
		Completed:         result.Completed,
		SourceFresh:       result.SourceFresh,
		ActiveRevision:    result.ActiveRevision,
		CandidateRevision: result.CandidateRevision,
		Reason:            result.Reason,
	}, nil
}

func outcome(err error) string {
	if err != nil {
		return "error"
	}
	return "ok"
}

// Handler authenticates and authorizes every request before it reaches the
// ConnectRPC service, and bounds concurrent unary calls and streams.
type Handler struct {
	auth    *Authenticator
	logins  []DeviceLogin
	mux     *http.ServeMux
	unary   chan struct{}
	streams chan struct{}
	audit   func(map[string]any)

	failures   sync.Mutex
	lastFailed time.Time
	suppressed int
}

// NewHandler mounts the service behind auth.
func NewHandler(service *Service, auth *Authenticator, logins []DeviceLogin, audit func(map[string]any)) *Handler {
	if audit == nil {
		audit = func(map[string]any) {}
	}
	server := connect.NewServer()
	controlv1connect.RegisterControlServiceHandler(server, service)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, server, connecthttp.WithReadMaxBytes(maxRequestBytes))
	return &Handler{auth: auth, logins: logins, mux: mux, audit: audit,
		unary: make(chan struct{}, maxConcurrentUnary), streams: make(chan struct{}, maxConcurrentStream)}
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	required, known := methodRoles[r.URL.Path]
	if !known || r.Method != http.MethodPost {
		writeError(w, http.StatusNotFound, "not_found", "unknown procedure")
		return
	}
	principal, err := h.auth.Authenticate(r.Context(), r.TLS, r.Header)
	switch {
	case errors.Is(err, ErrUnauthenticated):
		h.failed(r.URL.Path, "unauthenticated", principal)
		for _, login := range h.logins {
			w.Header().Set("X-IncusOps-OIDC-Issuer", login.Issuer)
			w.Header().Set("X-IncusOps-OIDC-ClientID", login.ClientID)
			w.Header().Set("X-IncusOps-OIDC-Audience", login.Audience)
			break
		}
		writeError(w, http.StatusUnauthorized, "unauthenticated", "authentication required")
		return
	case err != nil:
		h.failed(r.URL.Path, "permission_denied", principal)
		writeError(w, http.StatusForbidden, "permission_denied", "identity matches no control API rule")
		return
	case principal.Role < required:
		h.failed(r.URL.Path, "permission_denied", principal)
		writeError(w, http.StatusForbidden, "permission_denied", "role "+principal.Role.String()+" may not call this method")
		return
	}
	slots := h.unary
	if r.URL.Path == controlv1connect.ControlServiceWatchEventsProcedure {
		slots = h.streams
	}
	select {
	case slots <- struct{}{}:
		defer func() { <-slots }()
	default:
		writeError(w, http.StatusTooManyRequests, "resource_exhausted", "too many concurrent control API requests")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBytes)
	h.mux.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), principalKey{}, principal)))
}

// failed audits authentication and authorization failures, at most one
// record per second plus a count of suppressed ones.
func (h *Handler) failed(path, reason string, p Principal) {
	h.failures.Lock()
	now := time.Now()
	if now.Sub(h.lastFailed) < time.Second {
		h.suppressed++
		h.failures.Unlock()
		return
	}
	suppressed := h.suppressed
	h.lastFailed, h.suppressed = now, 0
	h.failures.Unlock()
	method := path[strings.LastIndex(path, "/")+1:]
	h.audit(map[string]any{"Kind": "audit", "Method": method, "Outcome": reason, "Auth": p.Method,
		"Issuer": p.Issuer, "Subject": p.Subject, "Suppressed": suppressed})
}

// writeError answers in the Connect unary error format. Connect clients map
// the HTTP status for streaming calls the same way.
func writeError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"code": code, "message": message})
}

// ServerTLSConfig requests, but does not require, a client certificate. The
// Authenticator decides whether a presented certificate is trusted, so
// bearer-token clients behind TLS passthrough work on the same listener.
func ServerTLSConfig(identity tls.Certificate) *tls.Config {
	return &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{identity},
		ClientAuth:   tls.RequestClientCert,
		NextProtos:   []string{"h2", "http/1.1"},
	}
}

// Config is one effective listener configuration.
type Config struct {
	Spec     manifest.ControlAPISpec
	Address  string
	Identity tls.Certificate
	Client   *http.Client
}
