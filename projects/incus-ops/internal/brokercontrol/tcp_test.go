package brokercontrol

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"github.com/sphr2k/incus-ops/internal/policy"
	"math/big"
	"net"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	pb "github.com/sphr2k/incus-ops/internal/brokercontrol/wire/v1"
	"github.com/sphr2k/incus-ops/internal/brokercontrol/wire/v1/controlpbconnect"
)

type tcpTestHandler struct {
	controlpbconnect.UnimplementedBrokerControlHandler
	hub *StatusHub
}

func (h tcpTestHandler) GetStatus(ctx context.Context, r *pb.StatusRequest) (*pb.BrokerStatus, error) {
	return h.hub.GetStatus(ctx, r)
}

func fixtureIssuer(t *testing.T) func(*x509.Certificate, ed25519.PrivateKey, x509.ExtKeyUsage) (tls.Certificate, *x509.Certificate, ed25519.PrivateKey) {
	now := time.Now()
	serial := int64(0)
	return func(parent *x509.Certificate, signer ed25519.PrivateKey, usage x509.ExtKeyUsage) (tls.Certificate, *x509.Certificate, ed25519.PrivateKey) {
		t.Helper()
		pub, key, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		serial++
		tmpl := &x509.Certificate{SerialNumber: big.NewInt(serial), NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour), BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature}
		if parent == nil {
			tmpl.IsCA = true
			tmpl.KeyUsage |= x509.KeyUsageCertSign
			parent, signer = tmpl, key
		} else {
			tmpl.ExtKeyUsage = []x509.ExtKeyUsage{usage}
			tmpl.IPAddresses = []net.IP{net.IPv4(127, 0, 0, 1)}
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, pub, signer)
		if err != nil {
			t.Fatal(err)
		}
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: cert}, cert, key
	}
}

func TestTCPPeerEnrollment(t *testing.T) {
	issue := fixtureIssuer(t)
	_, ca, key := issue(nil, nil, 0)
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	broker, _, _ := issue(ca, key, x509.ExtKeyUsageServerAuth)
	reconciler, _, _ := issue(ca, key, x509.ExtKeyUsageClientAuth)
	rotated, _, _ := issue(ca, key, x509.ExtKeyUsageClientAuth)
	foreign, _, _ := issue(ca, key, x509.ExtKeyUsageClientAuth)
	pin := func(c tls.Certificate) PeerPin { return sha256.Sum256(c.Certificate[0]) }
	for _, tt := range []struct {
		name                   string
		client                 tls.Certificate
		serverPins, clientPins []PeerPin
		want                   bool
	}{
		{"enrolled", reconciler, []PeerPin{pin(reconciler)}, []PeerPin{pin(broker)}, true},
		{"wrong broker", reconciler, []PeerPin{pin(reconciler)}, []PeerPin{pin(foreign)}, false},
		{"foreign reconciler", foreign, []PeerPin{pin(reconciler)}, []PeerPin{pin(broker)}, false},
		{"rotation overlap", rotated, []PeerPin{pin(reconciler), pin(rotated)}, []PeerPin{pin(broker)}, true},
		{"removed credential", reconciler, []PeerPin{pin(rotated)}, []PeerPin{pin(broker)}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			session := uuid.New()
			srv := httptest.NewUnstartedServer(Handler(tcpTestHandler{hub: NewStatusHub(session)}))
			tlsCfg, err := TCPTLSConfig(broker, roots, tt.serverPins)
			if err != nil {
				t.Fatal(err)
			}
			srv.TLS = tlsCfg
			srv.StartTLS()
			t.Cleanup(srv.Close)
			c, err := NewTCPClient(srv.URL, tt.client, roots, tt.clientPins)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(c.Close)
			status, err := c.GetStatus(t.Context())
			if tt.want && (err != nil || status.GetSession() != session.String()) {
				t.Fatalf("unexpected status %v: %v", status, err)
			}
			if !tt.want && err == nil {
				t.Fatal("unenrolled peer was accepted")
			}
		})
	}
}

func TestMemberClientsDoNotSharePeerPinsOrFallback(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	first, second := PeerPin{1}, PeerPin{2}
	// Construction does not dial; the TLS handshake tests above use real certs.
	identity := tls.Certificate{Certificate: [][]byte{{1}}, PrivateKey: ed25519.PrivateKey{1}}
	roots := x509.NewCertPool()
	peers := []MemberPeer{{Enrollment: a, Epoch: uuid.New(), Origin: "https://node-a.example", Pins: []PeerPin{first}}, {Enrollment: b, Epoch: uuid.New(), Origin: "https://node-b.example", Pins: []PeerPin{first}}}
	if _, err := NewMemberClients(identity, roots, peers); err == nil {
		t.Fatal("accepted a shared broker pin")
	}
	peers[1].Pins = []PeerPin{second}
	clients, err := NewMemberClients(identity, roots, peers)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(clients.Close)
	one, err := clients.ForMember(a)
	if err != nil {
		t.Fatal(err)
	}
	two, err := clients.ForMember(b)
	if err != nil || one == two {
		t.Fatalf("member transport not isolated: %v", err)
	}
	if client, err := clients.ForMember(uuid.New()); err == nil || client != nil {
		t.Fatal("unknown member fell back to a broker")
	}
	foreign := policy.Revision{Epoch: peers[1].Epoch, Generation: 1, Hash: strings.Repeat("a", 64)}
	if _, err := clients.ReadAck(t.Context(), a, foreign, time.Second); !errors.Is(err, ErrInvalidStatus) {
		t.Fatalf("cross-member epoch: %v", err)
	}
	peers[1].Epoch = peers[0].Epoch
	if _, err := NewMemberClients(identity, roots, peers); err == nil {
		t.Fatal("accepted shared broker epoch")
	}

}

func TestMemberPolicyRejectsForeignBundleBeforeDial(t *testing.T) {
	id, epoch := uuid.New(), uuid.New()
	// The nil transport would panic if invalid evidence reached the RPC path.
	clients := &MemberClients{byID: map[uuid.UUID]*Client{id: {}}, epochs: map[uuid.UUID]uuid.UUID{id: epoch}}
	for _, candidateEpoch := range []uuid.UUID{epoch, uuid.New()} {
		bundle := policy.Bundle{Version: policy.Version, Epoch: candidateEpoch, Generation: 1, Bindings: []policy.Binding{}}
		data, revision, err := bundle.Encode()
		if err != nil {
			t.Fatal(err)
		}
		if candidateEpoch == epoch {
			revision.Generation++
		}
		if err := clients.ApplyPolicy(t.Context(), id, data, revision); !errors.Is(err, ErrInvalidStatus) {
			t.Fatalf("invalid publication accepted: %v", err)
		}
	}
}

func TestMemberPolicyRoutingOverMutualTLS(t *testing.T) {
	issue := fixtureIssuer(t)
	_, ca, key := issue(nil, nil, 0)
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	identity, _, _ := issue(ca, key, x509.ExtKeyUsageClientAuth)
	peers := make([]MemberPeer, 2)
	handlers := make([]*memberTestBroker, 2)
	servers := make([]*httptest.Server, 2)
	for i := range peers {
		cert, _, _ := issue(ca, key, x509.ExtKeyUsageServerAuth)
		epoch := uuid.New()
		session := uuid.New()
		handler := &memberTestBroker{tcpTestHandler: tcpTestHandler{hub: NewStatusHub(session)}, epoch: epoch, session: session}
		srv := httptest.NewUnstartedServer(Handler(handler))
		cfg, err := TCPTLSConfig(cert, roots, []PeerPin{sha256.Sum256(identity.Certificate[0])})
		if err != nil {
			t.Fatal(err)
		}
		srv.TLS = cfg
		srv.StartTLS()
		t.Cleanup(srv.Close)
		peers[i] = MemberPeer{Enrollment: uuid.New(), Epoch: epoch, Origin: srv.URL, Pins: []PeerPin{sha256.Sum256(cert.Certificate[0])}}
		handlers[i], servers[i] = handler, srv
	}
	clients, err := NewMemberClients(identity, roots, peers)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(clients.Close)
	publish := func(i int, generation uint64) error {
		peer := peers[i]
		data, rev, err := (policy.Bundle{Version: policy.Version, Epoch: peer.Epoch, Generation: generation, Bindings: []policy.Binding{}}).Encode()
		if err != nil {
			return err
		}
		if err := clients.ApplyPolicy(t.Context(), peer.Enrollment, data, rev); err != nil {
			return err
		}
		_, err = clients.ReadAck(t.Context(), peer.Enrollment, rev, time.Second*10)
		return err
	}
	if err := publish(0, 1); err != nil {
		t.Fatal(err)
	}
	if handlers[1].writes.Load() != 0 {
		t.Fatal("publication reached the wrong peer")
	}
	if err := publish(1, 1); err != nil {
		t.Fatal(err)
	}
	servers[0].Close()
	if err := publish(0, 2); err == nil {
		t.Fatal("offline broker unexpectedly accepted publication")
	}
	if handlers[1].writes.Load() != 1 {
		t.Fatal("offline publication fell back to the healthy peer")
	}
	if err := publish(1, 2); err != nil {
		t.Fatal(err)
	}
}

type memberTestBroker struct {
	tcpTestHandler
	epoch, session uuid.UUID
	writes         atomic.Int32
}

func (b *memberTestBroker) ApplyPolicy(_ context.Context, req *pb.PolicyRequest) (*pb.PolicyReceipt, error) {
	snapshot, err := policy.DecodeBundle(req.CanonicalBundle)
	if err != nil || snapshot.Revision.Epoch != b.epoch {
		return nil, errors.New("incorrect fixture policy")
	}
	b.writes.Add(1)
	now := time.Now()
	b.hub.Publish(b.session, snapshot.Revision, policy.Ack{Version: policy.Version, Revision: snapshot.Revision, Ready: []string{}, RefreshedAt: now}, policy.RefreshReport{}, nil, now)
	return &pb.PolicyReceipt{Accepted: Revision(snapshot.Revision)}, nil
}
