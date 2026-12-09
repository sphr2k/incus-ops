package brokercontrol

import (
	"crypto/tls"
	"crypto/x509"
	"errors"

	"github.com/google/uuid"
)

// MemberPeer configures one broker enrollment. Pins may overlap during
// rotation within one enrollment, never between enrollments.
type MemberPeer struct {
	Enrollment uuid.UUID
	Origin     string
	Pins       []PeerPin
}

// MemberClients binds each enrollment to its own authenticated connection.
// A missing enrollment has no default broker or fallback transport.
type MemberClients struct{ byID map[uuid.UUID]*Client }

func NewMemberClients(identity tls.Certificate, roots *x509.CertPool, peers []MemberPeer) (*MemberClients, error) {
	if len(peers) == 0 {
		return nil, errors.New("broker control requires at least one member peer")
	}
	clients := &MemberClients{byID: make(map[uuid.UUID]*Client, len(peers))}
	pins := make(map[PeerPin]uuid.UUID)
	origins := make(map[string]bool, len(peers))
	for _, peer := range peers {
		if peer.Enrollment == uuid.Nil || clients.byID[peer.Enrollment] != nil || origins[peer.Origin] {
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
