package brokercontrol

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/sphr2k/incus-ops/internal/policy"
)

// MemberPeer configures one broker enrollment. Pins may overlap during
// rotation within one enrollment, never between enrollments.
type MemberPeer struct {
	Deployment uuid.UUID
	Enrollment uuid.UUID
	Epoch      uuid.UUID
	Origin     string
	Pins       []PeerPin
}

// MemberClients binds each enrollment to its own authenticated connection.
// A missing enrollment has no default broker or fallback transport.
type MemberClients struct {
	deployment uuid.UUID
	byID       map[uuid.UUID]*Client
	trusts     map[uuid.UUID]*PeerTrust
	epochs     map[uuid.UUID]uuid.UUID

	mu       sync.Mutex
	pinOwner map[PeerPin]uuid.UUID
}

func NewMemberClients(deployment uuid.UUID, identity tls.Certificate, roots *x509.CertPool, peers []MemberPeer) (*MemberClients, error) {
	return newMemberClients(deployment, peers, func(peer MemberPeer) (*PeerTrust, error) {
		return NewPeerTrust(ReconcilerIdentity(deployment), BrokerIdentity(deployment, peer.Enrollment), identity, roots, peer.Pins)
	})
}

// NewPinnedMemberClients binds each enrollment to a client that presents the
// reconciler's self-signed identity and accepts the broker by its pins only
// (ADR-042). A peer without pins admits no broker until RotateMemberPins
// names the certificate its broker published.
func NewPinnedMemberClients(deployment uuid.UUID, identity tls.Certificate, peers []MemberPeer) (*MemberClients, error) {
	return newMemberClients(deployment, peers, func(peer MemberPeer) (*PeerTrust, error) {
		return NewPinnedPeerTrust(ReconcilerIdentity(deployment), BrokerIdentity(deployment, peer.Enrollment), identity, peer.Pins)
	})
}

func newMemberClients(deployment uuid.UUID, peers []MemberPeer, newTrust func(MemberPeer) (*PeerTrust, error)) (*MemberClients, error) {
	if deployment == uuid.Nil || len(peers) == 0 {
		return nil, errors.New("broker control requires a deployment and at least one member peer")
	}
	clients := &MemberClients{
		deployment: deployment,
		byID:       make(map[uuid.UUID]*Client, len(peers)),
		trusts:     make(map[uuid.UUID]*PeerTrust, len(peers)),
		epochs:     make(map[uuid.UUID]uuid.UUID, len(peers)),
		pinOwner:   make(map[PeerPin]uuid.UUID),
	}
	origins := make(map[string]bool, len(peers))
	epochs := make(map[uuid.UUID]bool, len(peers))
	for _, peer := range peers {
		if peer.Deployment != deployment || peer.Epoch == uuid.Nil || epochs[peer.Epoch] || peer.Enrollment == uuid.Nil || clients.byID[peer.Enrollment] != nil || origins[peer.Origin] {
			clients.Close()
			return nil, errors.New("invalid or duplicate broker member enrollment or origin")
		}
		for _, pin := range peer.Pins {
			if prior := clients.pinOwner[pin]; prior != uuid.Nil && prior != peer.Enrollment {
				clients.Close()
				return nil, errors.New("broker certificate pin belongs to more than one member")
			}
			clients.pinOwner[pin] = peer.Enrollment
		}
		trust, err := newTrust(peer)
		if err != nil {
			clients.Close()
			return nil, err
		}
		client, err := NewTCPClientWithTrust(peer.Origin, trust)
		if err != nil {
			clients.Close()
			return nil, err
		}
		clients.byID[peer.Enrollment] = client
		clients.trusts[peer.Enrollment] = trust
		clients.epochs[peer.Enrollment] = peer.Epoch
		epochs[peer.Epoch] = true
		origins[peer.Origin] = true
	}
	return clients, nil
}

func (c *MemberClients) ForMember(id uuid.UUID) (*Client, error) {
	if client := c.byID[id]; client != nil {
		return client, nil
	}
	return nil, errors.New("broker member is not enrolled")
}

// RotateReconcilerIdentity updates the reconciler certificate across all
// enrolled members without modifying any policy epoch.
func (c *MemberClients) RotateReconcilerIdentity(identity tls.Certificate, roots *x509.CertPool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, trust := range c.trusts {
		if err := trust.UpdateIdentity(identity, roots); err != nil {
			return err
		}
	}
	return nil
}

// RotateMemberPins updates the allowed broker leaf pins for one enrollment
// (overlap followed by old-pin removal) without sharing pins across members
// or modifying any policy epoch. A pinned enrollment accepts an empty set,
// which admits no broker from then on.
func (c *MemberClients) RotateMemberPins(id uuid.UUID, pins []PeerPin) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	trust := c.trusts[id]
	if trust == nil {
		return errors.New("broker member is not enrolled")
	}
	if _, err := buildPinSet(pins, trust.Pinned()); err != nil {
		return err
	}
	for _, pin := range pins {
		if prior := c.pinOwner[pin]; prior != uuid.Nil && prior != id {
			return errors.New("broker certificate pin belongs to more than one member")
		}
	}
	if err := trust.UpdatePins(pins); err != nil {
		return err
	}
	for pin, owner := range c.pinOwner {
		if owner == id {
			delete(c.pinOwner, pin)
		}
	}
	for _, pin := range pins {
		c.pinOwner[pin] = id
	}
	return nil
}

// Close closes idle connections. Cancel in-flight RPCs through their contexts.
func (c *MemberClients) Close() {
	for _, client := range c.byID {
		client.Close()
	}
}

// ReadAck fetches live status only from the expected member and rejects
// revisions that belong to a different enrollment's policy epoch or scope.
func (c *MemberClients) ReadAck(ctx context.Context, id uuid.UUID, expected policy.Revision, maxAge time.Duration) (policy.Ack, error) {
	client, err := c.ForMember(id)
	if err != nil {
		return policy.Ack{}, err
	}
	if !expected.Valid() || expected.Epoch != c.epochs[id] {
		return policy.Ack{}, ErrInvalidStatus
	}
	status, err := client.GetStatus(ctx)
	if err != nil {
		return policy.Ack{}, err
	}
	return ScopedAck(status, Scope{Deployment: c.deployment, Member: id}, expected, time.Now(), maxAge)
}

// ApplyPolicy sends a durable publication only to its enrolled broker. Verify
// the bundle as well as the expected revision before crossing the network.
func (c *MemberClients) ApplyPolicy(ctx context.Context, id uuid.UUID, data []byte, expected policy.Revision) error {
	client, err := c.ForMember(id)
	if err != nil {
		return err
	}
	if !expected.Valid() || expected.Epoch != c.epochs[id] {
		return ErrInvalidStatus
	}
	snapshot, err := policy.DecodeBundle(data)
	if err != nil || snapshot.Revision != expected {
		return ErrInvalidStatus
	}
	return client.ApplyPolicy(ctx, data, expected)
}
