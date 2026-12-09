package brokercontrol

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/sphr2k/incus-ops/internal/policy"
)

// MemberPeer configures one broker enrollment. Pins may overlap during
// rotation within one enrollment, never between enrollments.
type MemberPeer struct {
	Enrollment uuid.UUID
	Epoch      uuid.UUID
	Origin     string
	Pins       []PeerPin
}

// MemberClients binds each enrollment to its own authenticated connection.
// A missing enrollment has no default broker or fallback transport.
type MemberClients struct {
	byID   map[uuid.UUID]*Client
	epochs map[uuid.UUID]uuid.UUID
}

func NewMemberClients(identity tls.Certificate, roots *x509.CertPool, peers []MemberPeer) (*MemberClients, error) {
	if len(peers) == 0 {
		return nil, errors.New("broker control requires at least one member peer")
	}
	clients := &MemberClients{byID: make(map[uuid.UUID]*Client, len(peers)), epochs: make(map[uuid.UUID]uuid.UUID, len(peers))}
	pins := make(map[PeerPin]uuid.UUID)
	origins := make(map[string]bool, len(peers))
	epochs := make(map[uuid.UUID]bool, len(peers))
	for _, peer := range peers {
		if peer.Epoch == uuid.Nil || epochs[peer.Epoch] || peer.Enrollment == uuid.Nil || clients.byID[peer.Enrollment] != nil || origins[peer.Origin] {
			clients.Close()
			return nil, errors.New("invalid or duplicate broker member enrollment or origin")
		}
		for _, pin := range peer.Pins {
			if prior := pins[pin]; prior != uuid.Nil && prior != peer.Enrollment {
				clients.Close()
				return nil, errors.New("broker certificate pin belongs to more than one member")
			}
			pins[pin] = peer.Enrollment
		}
		client, err := NewTCPClient(peer.Origin, identity, roots, peer.Pins)
		if err != nil {
			clients.Close()
			return nil, err
		}
		clients.byID[peer.Enrollment] = client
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

// Close closes idle connections. Cancel in-flight RPCs through their contexts.
func (c *MemberClients) Close() {
	for _, client := range c.byID {
		client.Close()
	}
}

// ReadAck fetches live status only from the expected member and rejects
// revisions that belong to a different enrollment's policy epoch.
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
	return Ack(status, expected, time.Now(), maxAge)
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
