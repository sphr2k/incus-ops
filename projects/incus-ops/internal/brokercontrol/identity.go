package brokercontrol

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net/url"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/google/uuid"

	pb "github.com/sphr2k/incus-ops/internal/brokercontrol/wire/v1"
)

const (
	// WireVersionHeader carries the explicit broker control wire revision.
	WireVersionHeader = "Incus-Ops-Wire-Version"
	// WireVersion is the single supported broker control wire revision.
	WireVersion = "1"

	identityScheme = "incus-ops"
	identityHost   = "control"
)

// Role identifies the control-plane participant encoded in a peer certificate.
type Role string

const (
	RoleReconciler Role = "reconciler"
	RoleBroker     Role = "broker"
)

// Scope binds control messages and transport peers to one deployment and member enrollment.
type Scope struct {
	Deployment uuid.UUID
	Member     uuid.UUID
}

func (s Scope) Valid() bool {
	return s.Deployment != uuid.Nil && s.Member != uuid.Nil
}

func (s Scope) Proto() *pb.Scope {
	if !s.Valid() {
		return nil
	}
	return &pb.Scope{Deployment: s.Deployment.String(), Member: s.Member.String()}
}

func (s Scope) Matches(raw *pb.Scope) bool {
	if !s.Valid() || raw == nil {
		return false
	}
	dep, err := uuid.Parse(raw.GetDeployment())
	if err != nil || dep != s.Deployment {
		return false
	}
	member, err := uuid.Parse(raw.GetMember())
	return err == nil && member == s.Member
}

// PeerIdentity binds an mTLS certificate to its deployment, role, and member enrollment.
type PeerIdentity struct {
	Deployment uuid.UUID
	Member     uuid.UUID
	Role       Role
}

func ReconcilerIdentity(deployment uuid.UUID) PeerIdentity {
	return PeerIdentity{Deployment: deployment, Role: RoleReconciler}
}

func BrokerIdentity(deployment, member uuid.UUID) PeerIdentity {
	return PeerIdentity{Deployment: deployment, Member: member, Role: RoleBroker}
}

func (id PeerIdentity) Valid() bool {
	if id.Deployment == uuid.Nil {
		return false
	}
	switch id.Role {
	case RoleReconciler:
		return id.Member == uuid.Nil
	case RoleBroker:
		return id.Member != uuid.Nil
	default:
		return false
	}
}

// URI returns the canonical X.509 URI SAN for this control-plane identity.
func (id PeerIdentity) URI() (*url.URL, error) {
	if !id.Valid() {
		return nil, errors.New("invalid broker control peer identity")
	}
	var path string
	switch id.Role {
	case RoleReconciler:
		path = "/v1/deployments/" + id.Deployment.String() + "/reconciler"
	case RoleBroker:
		path = "/v1/deployments/" + id.Deployment.String() + "/members/" + id.Member.String() + "/broker"
	}
	return &url.URL{Scheme: identityScheme, Host: identityHost, Path: path}, nil
}

// VerifyCert checks that the leaf certificate carries the exact control-plane
// URI SAN and compatible key usage for this identity.
func (id PeerIdentity) VerifyCert(cert *x509.Certificate) error {
	want, err := id.URI()
	if err != nil || cert == nil {
		return errors.New("invalid broker control peer certificate")
	}
	var matched int
	for _, u := range cert.URIs {
		if u == nil || u.Scheme != identityScheme {
			continue
		}
		if u.String() != want.String() {
			return errors.New("broker control peer certificate identity mismatch")
		}
		matched++
	}
	if matched != 1 {
		return errors.New("broker control peer certificate missing enrolled identity")
	}
	if len(cert.ExtKeyUsage) > 0 {
		wantUsage := x509.ExtKeyUsageServerAuth
		if id.Role == RoleReconciler {
			wantUsage = x509.ExtKeyUsageClientAuth
		}
		if !slices.Contains(cert.ExtKeyUsage, wantUsage) {
			return errors.New("broker control peer certificate has wrong extended key usage")
		}
	}
	return nil
}

type trustSnapshot struct {
	identity tls.Certificate
	roots    *x509.CertPool
	pins     map[PeerPin]bool
	// pinned trusts mutually pinned self-signed certificates (ADR-042):
	// no roots, no chain, no clock; the pin and identity decide, and an
	// empty pin set admits no peer.
	pinned bool
}

// PeerTrust holds rotatable local credentials, CA roots, and peer pins bound
// to immutable deployment and member identities. Rotating credentials or pins
// never changes the policy epoch.
type PeerTrust struct {
	local        PeerIdentity
	expectedPeer PeerIdentity
	current      atomic.Pointer[trustSnapshot]

	mu       sync.Mutex
	onUpdate []func()
	// reload runs before every peer verification (WatchPinsFile).
	reload atomic.Pointer[func()]
}

func NewPeerTrust(local, expectedPeer PeerIdentity, identity tls.Certificate, roots *x509.CertPool, pins []PeerPin) (*PeerTrust, error) {
	if !local.Valid() || !expectedPeer.Valid() || local.Deployment != expectedPeer.Deployment || local.Role == expectedPeer.Role {
		return nil, errors.New("broker control requires matching deployment and distinct local/peer roles")
	}
	return newPeerTrust(local, expectedPeer, identity, roots, pins, false)
}

// NewPinnedPeerTrust trusts the peer by the pins of its self-signed
// certificate only (ADR-042). The pin set may be empty while the peer's
// certificate is not known yet; such a trust admits no peer.
func NewPinnedPeerTrust(local, expectedPeer PeerIdentity, identity tls.Certificate, pins []PeerPin) (*PeerTrust, error) {
	return newPeerTrust(local, expectedPeer, identity, nil, pins, true)
}

func newPeerTrust(local, expectedPeer PeerIdentity, identity tls.Certificate, roots *x509.CertPool, pins []PeerPin, pinned bool) (*PeerTrust, error) {
	if !local.Valid() || !expectedPeer.Valid() || local.Deployment != expectedPeer.Deployment || local.Role == expectedPeer.Role {
		return nil, errors.New("broker control requires matching deployment and distinct local/peer roles")
	}
	snap, err := buildTrustSnapshot(local, identity, roots, pins, pinned)
	if err != nil {
		return nil, err
	}
	t := &PeerTrust{local: local, expectedPeer: expectedPeer}
	t.current.Store(snap)
	return t, nil
}

// Pinned reports whether the trust accepts pinned self-signed peers only.
func (t *PeerTrust) Pinned() bool { return t != nil && t.current.Load().pinned }

// SetReload makes fn run before every peer verification, during handshakes
// and on every request, so pins it loads take effect at once. WatchPinsFile
// uses it; fn must be cheap when nothing changed.
func (t *PeerTrust) SetReload(fn func()) { t.reload.Store(&fn) }

func buildTrustSnapshot(local PeerIdentity, identity tls.Certificate, roots *x509.CertPool, pins []PeerPin, pinned bool) (*trustSnapshot, error) {
	if (roots == nil && !pinned) || len(identity.Certificate) == 0 || identity.PrivateKey == nil {
		return nil, errors.New("broker control requires a TLS identity and dedicated roots")
	}
	if pinned {
		roots = nil
	}
	leaf := identity.Leaf
	if leaf == nil {
		var err error
		leaf, err = x509.ParseCertificate(identity.Certificate[0])
		if err != nil {
			return nil, errors.New("cannot parse broker control TLS certificate")
		}
		identity.Leaf = leaf
	}
	if err := local.VerifyCert(leaf); err != nil {
		return nil, err
	}
	allowed, err := buildPinSet(pins, pinned)
	if err != nil {
		return nil, err
	}
	snap := &trustSnapshot{identity: identity, pins: allowed, pinned: pinned}
	if roots != nil {
		snap.roots = roots.Clone()
	}
	return snap, nil
}

func buildPinSet(pins []PeerPin, allowEmpty bool) (map[PeerPin]bool, error) {
	allowed := make(map[PeerPin]bool, len(pins))
	for _, pin := range pins {
		if pin == (PeerPin{}) {
			return nil, errors.New("empty broker control peer pin")
		}
		allowed[pin] = true
	}
	if len(allowed) == 0 && !allowEmpty {
		return nil, errors.New("broker control requires enrolled peer pins")
	}
	return allowed, nil
}

func (t *PeerTrust) Scope() Scope {
	if t == nil {
		return Scope{}
	}
	if t.local.Role == RoleBroker {
		return Scope{Deployment: t.local.Deployment, Member: t.local.Member}
	}
	return Scope{Deployment: t.expectedPeer.Deployment, Member: t.expectedPeer.Member}
}

func (t *PeerTrust) addOnUpdate(fn func()) {
	if fn == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.onUpdate = append(t.onUpdate, fn)
}

func (t *PeerTrust) notifyUpdate() {
	t.mu.Lock()
	callbacks := slices.Clone(t.onUpdate)
	t.mu.Unlock()
	for _, fn := range callbacks {
		fn()
	}
}

// Update atomically rotates local credentials, CA roots, and/or allowed peer pins.
func (t *PeerTrust) Update(identity tls.Certificate, roots *x509.CertPool, pins []PeerPin) error {
	if t == nil {
		return errors.New("nil broker control trust")
	}
	snap, err := buildTrustSnapshot(t.local, identity, roots, pins, t.current.Load().pinned)
	if err != nil {
		return err
	}
	t.current.Store(snap)
	t.notifyUpdate()
	return nil
}

// UpdatePins atomically updates the allowed peer certificate pins for rotation
// overlap and subsequent old-pin removal without altering the policy epoch.
func (t *PeerTrust) UpdatePins(pins []PeerPin) error {
	if t == nil {
		return errors.New("nil broker control trust")
	}
	prev := t.current.Load()
	allowed, err := buildPinSet(pins, prev.pinned)
	if err != nil {
		return err
	}
	next := &trustSnapshot{identity: prev.identity, pins: allowed, pinned: prev.pinned}
	if prev.roots != nil {
		next.roots = prev.roots.Clone()
	}
	t.current.Store(next)
	t.notifyUpdate()
	return nil
}

// UpdateIdentity atomically rotates the local certificate and roots while
// preserving the current allowed peer pins.
func (t *PeerTrust) UpdateIdentity(identity tls.Certificate, roots *x509.CertPool) error {
	if t == nil {
		return errors.New("nil broker control trust")
	}
	prev := t.current.Load()
	if roots == nil {
		roots = prev.roots
	}
	pins := make([]PeerPin, 0, len(prev.pins))
	for pin := range prev.pins {
		pins = append(pins, pin)
	}
	return t.Update(identity, roots, pins)
}

// VerifyConnectionState validates the peer leaf certificate chain, pin, and
// enrolled identity against the current rotatable trust snapshot. It is used
// during TLS handshakes and on every request over established connections.
func (t *PeerTrust) VerifyConnectionState(state tls.ConnectionState) error {
	if t == nil {
		return errors.New("nil broker control trust")
	}
	if reload := t.reload.Load(); reload != nil {
		(*reload)()
	}
	snap := t.current.Load()
	if snap.pinned {
		return t.verifyPinned(snap, state)
	}
	if len(state.PeerCertificates) == 0 || snap.roots == nil {
		return errors.New("broker control peer is not verified")
	}
	leaf := state.PeerCertificates[0]
	intermediates := x509.NewCertPool()
	for _, cert := range state.PeerCertificates[1:] {
		intermediates.AddCert(cert)
	}
	opts := x509.VerifyOptions{
		Roots:         snap.roots,
		Intermediates: intermediates,
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	if t.expectedPeer.Role == RoleReconciler {
		opts.KeyUsages = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
	} else {
		opts.DNSName = state.ServerName
	}
	if _, err := leaf.Verify(opts); err != nil {
		return errors.New("broker control peer certificate chain is not trusted")
	}
	if !snap.pins[sha256.Sum256(leaf.Raw)] {
		return errors.New("broker control peer is not enrolled")
	}
	return t.expectedPeer.VerifyCert(leaf)
}

// verifyPinned accepts exactly one self-signed peer certificate whose pin is
// enrolled and which carries the expected identity. Neither a CA chain nor
// the validity dates take part: a pinned certificate does not expire, and a
// clock cannot revoke or revive it.
func (t *PeerTrust) verifyPinned(snap *trustSnapshot, state tls.ConnectionState) error {
	if len(state.PeerCertificates) != 1 {
		return errors.New("broker control peer is not verified")
	}
	leaf := state.PeerCertificates[0]
	if !snap.pins[sha256.Sum256(leaf.Raw)] {
		return errors.New("broker control peer is not enrolled")
	}
	return t.expectedPeer.VerifyCert(leaf)
}

func (t *PeerTrust) ServerTLSConfig() (*tls.Config, error) {
	if t == nil || t.local.Role != RoleBroker {
		return nil, errors.New("broker control server requires a broker identity")
	}
	snap := t.current.Load()
	cfg := serverConfig(snap, t.VerifyConnectionState)
	cfg.GetConfigForClient = func(*tls.ClientHelloInfo) (*tls.Config, error) {
		return serverConfig(t.current.Load(), t.VerifyConnectionState), nil
	}
	return cfg, nil
}

// serverConfig requires a client certificate. A pinned trust lets the
// handshake accept any certificate and decides in VerifyConnection; a CA
// trust also has the TLS stack verify the chain.
func serverConfig(snap *trustSnapshot, verify func(tls.ConnectionState) error) *tls.Config {
	cfg := &tls.Config{
		MinVersion:       tls.VersionTLS13,
		Certificates:     []tls.Certificate{snap.identity},
		ClientAuth:       tls.RequireAndVerifyClientCert,
		VerifyConnection: verify,
	}
	if snap.pinned {
		cfg.ClientAuth = tls.RequireAnyClientCert
	} else {
		cfg.ClientCAs = snap.roots.Clone()
	}
	return cfg
}

func (t *PeerTrust) ClientTLSConfig() (*tls.Config, error) {
	if t == nil || t.local.Role != RoleReconciler {
		return nil, errors.New("broker control client requires a reconciler identity")
	}
	return &tls.Config{
		MinVersion: tls.VersionTLS13,
		// Chain, hostname/IP, pin, and deployment/member URI SAN verification
		// run against the current rotatable root pool in VerifyConnectionState.
		InsecureSkipVerify: true,
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			cur := t.current.Load()
			return &cur.identity, nil
		},
		VerifyConnection: t.VerifyConnectionState,
	}, nil
}
