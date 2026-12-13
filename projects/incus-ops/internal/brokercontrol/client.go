package brokercontrol

import (
	"context"
	"errors"
	"net"
	"net/http"
	"path/filepath"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	pb "github.com/sphr2k/incus-ops/internal/brokercontrol/wire/v1"
	"github.com/sphr2k/incus-ops/internal/brokercontrol/wire/v1/controlpbconnect"
	"github.com/sphr2k/incus-ops/internal/policy"
)

const SocketName = "control.sock"
const maxMessageBytes = policy.MaxBundleSize + 4096
const maxAuthenticatedObservationLead = 100 * time.Millisecond

type Client struct {
	http  *http.Client
	wire  controlpbconnect.BrokerControlClient
	scope Scope
	trust *PeerTrust
}

func NewClient(socketPath string) (*Client, error) {
	if !filepath.IsAbs(socketPath) {
		return nil, errors.New("absolute broker control socket required")
	}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, "unix", socketPath)
		},
		MaxIdleConnsPerHost: 2, IdleConnTimeout: 30 * time.Second,
	}
	h := &http.Client{
		Transport:     wireVersionTransport{base: transport, version: WireVersion},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	wire := connect.NewClient(connecthttp.NewTransport(h, "http://broker.local", connecthttp.WithReadMaxBytes(maxMessageBytes)))
	return &Client{http: h, wire: controlpbconnect.NewBrokerControlClient(wire)}, nil
}

func (c *Client) Close() { c.http.CloseIdleConnections() }

func (c *Client) Scope() Scope { return c.scope }

func (c *Client) Trust() *PeerTrust { return c.trust }

func (c *Client) GetStatus(ctx context.Context) (*pb.BrokerStatus, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	status, err := c.wire.GetStatus(ctx, &pb.StatusRequest{Scope: c.scope.Proto()})
	if err != nil {
		return nil, err
	}
	if c.scope.Valid() && !c.scope.Matches(status.GetScope()) {
		return nil, AckRejection{Reason: "scope_mismatch"}
	}
	if c.trust != nil && c.scope.Valid() {
		capAuthenticatedObservationLead(status, time.Now())
	}
	return status, nil
}

// The broker samples a unary response after receiving the TLS request. Small
// wall-clock differences can still put its timestamp ahead of the receiver.
// Cap that lead when bounding age in the receiver's clock domain.
func capAuthenticatedObservationLead(status *pb.BrokerStatus, receivedAt time.Time) {
	lead := time.Unix(0, status.GetObservedAtUnixNano()).Sub(receivedAt)
	if lead > 0 && lead <= maxAuthenticatedObservationLead {
		status.ObservedAtUnixNano = receivedAt.UnixNano()
	}
}

// Watch delivers an initial full snapshot on every connection. It returns on
// disconnect; the consumer owns retry and invalidation of observed readiness.
func (c *Client) Watch(ctx context.Context, receive func(*pb.BrokerStatus)) error {
	stream, err := c.wire.WatchStatus(ctx, &pb.StatusRequest{Scope: c.scope.Proto()})
	if err != nil {
		return err
	}
	defer func() { _ = stream.Close() }()
	for {
		status, err := stream.Receive()
		if err != nil {
			return err
		}
		if c.scope.Valid() && !c.scope.Matches(status.GetScope()) {
			return ErrInvalidStatus
		}
		receive(status)
	}
}

// ApplyPolicy sends the exact durable outbox bytes. A retry of the same
// revision is idempotent; a transport error is not proof of rejection.
func (c *Client) ApplyPolicy(ctx context.Context, data []byte, expected policy.Revision) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	receipt, err := c.wire.ApplyPolicy(ctx, &pb.PolicyRequest{
		Revision:        Revision(expected),
		CanonicalBundle: data,
		Scope:           c.scope.Proto(),
	})
	if err != nil {
		return err
	}
	if receipt == nil || !proto.Equal(receipt.Accepted, Revision(expected)) {
		return ErrInvalidStatus
	}
	return nil
}

// ClaimRefresh claims one changed event for activation.
func (c *Client) ClaimRefresh(ctx context.Context, revision policy.Revision, session uuid.UUID, binding string, startup, event, claim uuid.UUID) (bool, error) {
	return c.claim(ctx, revision, session, binding, startup, event, claim, false)
}

// ConfirmLiveApplied reports that the materializer applied the Live outputs
// delivered for an event this claim already holds.
func (c *Client) ConfirmLiveApplied(ctx context.Context, revision policy.Revision, session uuid.UUID, binding string, startup, event, claim uuid.UUID) (bool, error) {
	return c.claim(ctx, revision, session, binding, startup, event, claim, true)
}

func (c *Client) claim(ctx context.Context, revision policy.Revision, session uuid.UUID, binding string, startup, event, claim uuid.UUID, applied bool) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	receipt, err := c.wire.ClaimRefresh(ctx, &pb.ClaimRequest{
		Revision: Revision(revision),
		Session:  session.String(),
		Binding:  binding,
		Startup:  startup.String(),
		Event:    event.String(),
		Claim:    claim.String(),
		Scope:    c.scope.Proto(),
		Applied:  applied,
	})
	if err != nil {
		return false, err
	}
	return receipt != nil && receipt.Claimed, nil
}

func (c *Client) PrepareStartup(ctx context.Context, revision policy.Revision, session uuid.UUID, binding string, startup uuid.UUID) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	status, err := c.GetStatus(ctx)
	if err != nil {
		return err
	}
	if _, err := Ack(status, revision, time.Now(), 20*time.Second); err != nil || status.Session != session.String() || status.Refresh[binding] == nil {
		return ErrInvalidStatus
	}
	receipt, err := c.wire.PrepareStartup(ctx, &pb.StartupRequest{
		Revision:        Revision(revision),
		Session:         session.String(),
		Binding:         binding,
		Startup:         startup.String(),
		PreviousStartup: status.Refresh[binding].ArmedStartup,
		Scope:           c.scope.Proto(),
	})
	if err != nil {
		return err
	}
	if receipt == nil || receipt.Startup != startup.String() {
		return ErrInvalidStatus
	}
	return nil
}

// PushMaterial calls the reserved material-push RPC on this same endpoint (#332).
func (c *Client) PushMaterial(ctx context.Context, req *pb.PushMaterialRequest) (*pb.PushMaterialReceipt, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	call := proto.CloneOf(req)
	if call == nil {
		call = &pb.PushMaterialRequest{}
	}
	if c.scope.Valid() {
		call.Scope = c.scope.Proto()
	}
	return c.wire.PushMaterial(ctx, call)
}

// RefreshReport is a typed translation of a current observation. Secret
// values, candidate payloads and rendered digests are never in this contract.
func RefreshReport(status *pb.BrokerStatus, expected policy.Revision, now time.Time, maxAge time.Duration) (policy.RefreshReport, error) {
	ack, err := Ack(status, expected, now, maxAge)
	if err != nil {
		return policy.RefreshReport{}, err
	}
	session, err := uuid.Parse(status.Session)
	if err != nil {
		return policy.RefreshReport{}, ErrInvalidStatus
	}
	report := policy.RefreshReport{Revision: expected, Session: session, RefreshedAt: ack.RefreshedAt, Results: make(map[string]policy.RefreshResult, len(status.Refresh))}
	for id, r := range status.Refresh {
		if !policy.ValidBindingID(id) || r == nil {
			return policy.RefreshReport{}, ErrInvalidStatus
		}
		var result policy.RefreshResult
		if r.Startup != "" {
			result.Startup, err = uuid.Parse(r.Startup)
			if err != nil || result.Startup == uuid.Nil {
				return policy.RefreshReport{}, ErrInvalidStatus
			}
		}
		if r.Event != "" {
			result.Event, err = uuid.Parse(r.Event)
			if err != nil || result.Event == uuid.Nil {
				return policy.RefreshReport{}, ErrInvalidStatus
			}
		}
		result.Generations = policy.RefreshGenerations{
			RestartApplied: r.RestartAppliedGeneration, RestartPublished: r.RestartPublishedGeneration,
			LiveApplied: r.LiveAppliedGeneration, LivePublished: r.LivePublishedGeneration,
		}
		if g := result.Generations; g.RestartPublished < g.RestartApplied || g.LivePublished < g.LiveApplied ||
			(g != (policy.RefreshGenerations{}) && result.Startup == uuid.Nil) {
			return policy.RefreshReport{}, ErrInvalidStatus
		}
		result.AppliedCertificates, err = ParseCertificateGenerations(r.GetAppliedCertificates())
		if err != nil || (len(result.AppliedCertificates.Restart) != 0 && result.Generations.RestartApplied == 0) ||
			(len(result.AppliedCertificates.Live) != 0 && result.Generations.LiveApplied == 0) {
			return policy.RefreshReport{}, ErrInvalidStatus
		}
		if r.CheckedAtUnixNano != 0 {
			result.CheckedAt = time.Unix(0, r.CheckedAtUnixNano)
		}
		if r.StartupConfirmedAtUnixNano != 0 {
			if result.Startup == uuid.Nil {
				return policy.RefreshReport{}, ErrInvalidStatus
			}
			result.StartupConfirmedAt = time.Unix(0, r.StartupConfirmedAtUnixNano)
		}
		switch r.State {
		case pb.RefreshState_REFRESH_STATE_UNCONFIRMED:
			result.State = policy.RefreshUnconfirmed
			if result.Startup != uuid.Nil || result.Event != uuid.Nil {
				return policy.RefreshReport{}, ErrInvalidStatus
			}
		case pb.RefreshState_REFRESH_STATE_UNAVAILABLE, pb.RefreshState_REFRESH_STATE_UNCHANGED:
			result.State = policy.RefreshUnchanged
			if r.State == pb.RefreshState_REFRESH_STATE_UNAVAILABLE {
				result.State = policy.RefreshUnavailable
			}
			if result.Startup == uuid.Nil || result.Event != uuid.Nil {
				return policy.RefreshReport{}, ErrInvalidStatus
			}
		case pb.RefreshState_REFRESH_STATE_CHANGED:
			result.State = policy.RefreshChanged
			if result.Startup == uuid.Nil || result.Event == uuid.Nil {
				return policy.RefreshReport{}, ErrInvalidStatus
			}
			result.Restart, result.Live = r.RestartChanged, r.LiveChanged
		default:
			return policy.RefreshReport{}, ErrInvalidStatus
		}
		report.Results[id] = result
	}
	return report, nil
}
