package brokercontrol

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	pb "github.com/sphr2k/incus-ops/internal/brokercontrol/wire/v1"
	"github.com/sphr2k/incus-ops/internal/policy"
)

const (
	// MaxMaterialPayloadBytes bounds the total secret payload bytes per push.
	MaxMaterialPayloadBytes = policy.MaxResolutionBody
	maxMaterialGenLength    = 128
)

var (
	// ErrInvalidMaterial indicates an invalid, stale, conflicting, or unready material bundle or observation.
	ErrInvalidMaterial = errors.New("invalid, stale, or unready broker material")
)

// MaterialBundle is a bounded, authorized set of pre-resolved workload values
// pushed over the private ConnectRPC TCP/mTLS endpoint to one enrolled broker.
// Secret values live only in RAM and are never persisted in journal or logs.
type MaterialBundle struct {
	Revision           policy.Revision
	Session            uuid.UUID
	Binding            string
	Incarnation        uuid.UUID
	MaterialRevision   uint64
	MaterialGeneration string
	IssuedAt           time.Time
	FreshUntil         time.Time
	Env                map[string]string
	Files              map[string]string
	Certificates       policy.CertificateGenerations
}

// MaterialReadiness is the metadata-only observation of a binding's resident
// material state on a broker. It never contains secret values or digests.
type MaterialReadiness struct {
	Incarnation        uuid.UUID
	MaterialRevision   uint64
	MaterialGeneration string
	IssuedAt           time.Time
	FreshUntil         time.Time
	Ready              bool
	Certificates       policy.CertificateGenerations
}

// ValidMaterialGeneration checks that an opaque generation ID is non-empty,
// bounded, and restricted to safe ASCII token characters.
func ValidMaterialGeneration(gen string) bool {
	if len(gen) == 0 || len(gen) > maxMaterialGenLength {
		return false
	}
	for i := 0; i < len(gen); i++ {
		c := gen[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' {
			continue
		}
		return false
	}
	return true
}

// Validate checks structural and size bounds before crossing the network.
func (b MaterialBundle) Validate() error {
	if !b.Revision.Valid() || b.Session == uuid.Nil || !policy.ValidBindingID(b.Binding) ||
		b.Incarnation == uuid.Nil || b.MaterialRevision == 0 || !ValidMaterialGeneration(b.MaterialGeneration) {
		return ErrInvalidMaterial
	}
	if b.IssuedAt.IsZero() || b.FreshUntil.IsZero() || !b.FreshUntil.After(b.IssuedAt) {
		return ErrInvalidMaterial
	}
	if len(b.Env)+len(b.Files) == 0 {
		return ErrInvalidMaterial
	}
	size, valid := certificateMetadataSize(b.Certificates)
	if !valid {
		return ErrInvalidMaterial
	}
	for k, v := range b.Env {
		if !policy.ValidEnvName(k) || !utf8.ValidString(v) || strings.ContainsRune(v, 0) {
			return ErrInvalidMaterial
		}
		size += len(k) + len(v)
		if size > MaxMaterialPayloadBytes {
			return ErrInvalidMaterial
		}
	}
	for k, v := range b.Files {
		if !policy.ValidSecretFile(k) || !utf8.ValidString(v) || strings.ContainsRune(v, 0) {
			return ErrInvalidMaterial
		}
		size += len(k) + len(v)
		if size > MaxMaterialPayloadBytes {
			return ErrInvalidMaterial
		}
	}
	return nil
}

func (b MaterialBundle) proto(scope Scope) *pb.PushMaterialRequest {
	return &pb.PushMaterialRequest{
		Scope:              scope.Proto(),
		Revision:           Revision(b.Revision),
		Session:            b.Session.String(),
		Binding:            b.Binding,
		Incarnation:        b.Incarnation.String(),
		MaterialRevision:   b.MaterialRevision,
		MaterialGeneration: b.MaterialGeneration,
		IssuedAtUnixNano:   b.IssuedAt.UnixNano(),
		FreshUntilUnixNano: b.FreshUntil.UnixNano(),
		Env:                maps.Clone(b.Env),
		Files:              maps.Clone(b.Files),
		Certificates:       certificateGenerationsProto(b.Certificates),
	}
}

func materialStatusProto(m MaterialReadiness) *pb.MaterialStatus {
	return &pb.MaterialStatus{
		Incarnation:        optionalUUID(m.Incarnation),
		MaterialRevision:   m.MaterialRevision,
		MaterialGeneration: m.MaterialGeneration,
		IssuedAtUnixNano:   optionalTime(m.IssuedAt),
		FreshUntilUnixNano: optionalTime(m.FreshUntil),
		Ready:              m.Ready,
		Certificates:       certificateGenerationsProto(m.Certificates),
	}
}

func parseMaterialStatus(raw *pb.MaterialStatus) (MaterialReadiness, error) {
	if raw == nil {
		return MaterialReadiness{}, ErrInvalidMaterial
	}
	incarnation, err := uuid.Parse(raw.GetIncarnation())
	if err != nil || incarnation == uuid.Nil {
		return MaterialReadiness{}, ErrInvalidMaterial
	}
	if raw.GetMaterialRevision() == 0 || !ValidMaterialGeneration(raw.GetMaterialGeneration()) {
		return MaterialReadiness{}, ErrInvalidMaterial
	}
	if raw.GetIssuedAtUnixNano() <= 0 || raw.GetFreshUntilUnixNano() <= raw.GetIssuedAtUnixNano() {
		return MaterialReadiness{}, ErrInvalidMaterial
	}
	certificates, err := ParseCertificateGenerations(raw.GetCertificates())
	if err != nil {
		return MaterialReadiness{}, err
	}
	return MaterialReadiness{
		Certificates:       certificates,
		Incarnation:        incarnation,
		MaterialRevision:   raw.GetMaterialRevision(),
		MaterialGeneration: raw.GetMaterialGeneration(),
		IssuedAt:           time.Unix(0, raw.GetIssuedAtUnixNano()),
		FreshUntil:         time.Unix(0, raw.GetFreshUntilUnixNano()),
		Ready:              raw.GetReady(),
	}, nil
}

func certificateMetadataSize(g policy.CertificateGenerations) (int, bool) {
	size := 0
	for _, scope := range []map[string]string{g.Restart, g.Live} {
		for name, generation := range scope {
			if !policy.ValidFileKey(name) || !ValidMaterialGeneration(generation) {
				return 0, false
			}
			size += len(name) + len(generation)
			if size > MaxMaterialPayloadBytes {
				return 0, false
			}
		}
	}
	return size, true
}

func certificateGenerationsProto(g policy.CertificateGenerations) *pb.CertificateGenerations {
	if len(g.Restart)+len(g.Live) == 0 {
		return nil
	}
	return &pb.CertificateGenerations{Restart: maps.Clone(g.Restart), Live: maps.Clone(g.Live)}
}

func ParseCertificateGenerations(raw *pb.CertificateGenerations) (policy.CertificateGenerations, error) {
	g := policy.CertificateGenerations{Restart: raw.GetRestart(), Live: raw.GetLive()}
	if _, valid := certificateMetadataSize(g); !valid {
		return policy.CertificateGenerations{}, ErrInvalidMaterial
	}
	return g.Clone(), nil
}

// ConfirmMaterial independently validates that a live BrokerStatus proves
// current policy readiness AND matching, non-expired material readiness for
// the exact deployment/member scope, policy revision, broker session, binding,
// workload incarnation, and opaque material generation.
func ConfirmMaterial(
	status *pb.BrokerStatus,
	scope Scope,
	expected policy.Revision,
	session uuid.UUID,
	binding string,
	incarnation uuid.UUID,
	generation string,
	now time.Time,
	maxAge time.Duration,
) (MaterialReadiness, error) {
	if session == uuid.Nil || !policy.ValidBindingID(binding) || incarnation == uuid.Nil || !ValidMaterialGeneration(generation) {
		return MaterialReadiness{}, ErrInvalidMaterial
	}
	var (
		ack policy.Ack
		err error
	)
	if scope.Valid() {
		ack, err = ScopedAck(status, scope, expected, now, maxAge)
	} else {
		ack, err = Ack(status, expected, now, maxAge)
	}
	if err != nil || status.GetSession() != session.String() || !slices.Contains(ack.Ready, binding) {
		return MaterialReadiness{}, ErrInvalidMaterial
	}
	readiness, err := parseMaterialStatus(status.GetMaterial()[binding])
	if err != nil {
		return MaterialReadiness{}, ErrInvalidMaterial
	}
	if !readiness.Ready || readiness.Incarnation != incarnation || readiness.MaterialGeneration != generation || !now.Before(readiness.FreshUntil) {
		return MaterialReadiness{}, ErrInvalidMaterial
	}
	return readiness, nil
}

// PushMaterialBundle sends a validated, bounded workload material bundle and
// verifies that the broker receipt matches every identity and revision field.
func (c *Client) PushMaterialBundle(ctx context.Context, bundle MaterialBundle) error {
	if err := bundle.Validate(); err != nil {
		return err
	}
	receipt, err := c.PushMaterial(ctx, bundle.proto(c.scope))
	if err != nil {
		return err
	}
	if receipt == nil || !receipt.GetAccepted() {
		return ErrInvalidMaterial
	}
	if c.scope.Valid() && !c.scope.Matches(receipt.GetScope()) {
		return ErrInvalidMaterial
	}
	if !proto.Equal(receipt.GetRevision(), Revision(bundle.Revision)) ||
		receipt.GetSession() != bundle.Session.String() ||
		receipt.GetBinding() != bundle.Binding ||
		receipt.GetIncarnation() != bundle.Incarnation.String() ||
		receipt.GetMaterialRevision() != bundle.MaterialRevision ||
		receipt.GetMaterialGeneration() != bundle.MaterialGeneration {
		return ErrInvalidMaterial
	}
	return nil
}

// PushMaterial routes a validated workload material bundle strictly to its
// enrolled member broker after verifying epoch ownership before dialing.
func (c *MemberClients) PushMaterial(ctx context.Context, id uuid.UUID, bundle MaterialBundle) error {
	client, err := c.ForMember(id)
	if err != nil {
		return err
	}
	if err := bundle.Validate(); err != nil {
		return err
	}
	if bundle.Revision.Epoch != c.epochs[id] {
		return ErrInvalidMaterial
	}
	return client.PushMaterialBundle(ctx, bundle)
}

// ConfirmMaterial queries live status from the enrolled member broker and
// verifies matching policy and material readiness for the exact binding.
func (c *MemberClients) ConfirmMaterial(
	ctx context.Context,
	id uuid.UUID,
	expected policy.Revision,
	session uuid.UUID,
	binding string,
	incarnation uuid.UUID,
	generation string,
	maxAge time.Duration,
) (MaterialReadiness, error) {
	client, err := c.ForMember(id)
	if err != nil {
		return MaterialReadiness{}, err
	}
	if !expected.Valid() || expected.Epoch != c.epochs[id] {
		return MaterialReadiness{}, ErrInvalidMaterial
	}
	status, err := client.GetStatus(ctx)
	if err != nil {
		return MaterialReadiness{}, err
	}
	return ConfirmMaterial(status, Scope{Deployment: c.deployment, Member: id}, expected, session, binding, incarnation, generation, time.Now(), maxAge)
}
