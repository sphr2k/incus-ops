package brokercontrol

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"

	pb "github.com/sphr2k/incus-ops/internal/brokercontrol/wire/v1"
	"github.com/sphr2k/incus-ops/internal/brokercontrol/wire/v1/controlpbconnect"
	"github.com/sphr2k/incus-ops/internal/policy"
)

type tcpTestHandler struct {
	controlpbconnect.UnimplementedBrokerControlHandler
	hub *StatusHub
}

func (h tcpTestHandler) GetStatus(ctx context.Context, r *pb.StatusRequest) (*pb.BrokerStatus, error) {
	return h.hub.GetStatus(ctx, r)
}

func (h tcpTestHandler) WatchStatus(ctx context.Context, r *pb.StatusRequest, stream controlpbconnect.BrokerControlWatchStatusServerStream) error {
	return h.hub.WatchStatus(ctx, r, stream)
}

func (h tcpTestHandler) PushMaterial(_ context.Context, r *pb.PushMaterialRequest) (*pb.PushMaterialReceipt, error) {
	if h.hub.Scope().Valid() && !h.hub.Scope().Matches(r.GetScope()) {
		return nil, connect.NewError(connect.CodePermissionDenied, "broker scope mismatch")
	}
	return nil, connect.NewError(connect.CodeUnimplemented, "broker material push is reserved for #332")
}

func fixtureIssuer(t *testing.T) func(*x509.Certificate, ed25519.PrivateKey, PeerIdentity) (tls.Certificate, *x509.Certificate, ed25519.PrivateKey) {
	now := time.Now()
	serial := int64(0)
	return func(parent *x509.Certificate, signer ed25519.PrivateKey, id PeerIdentity) (tls.Certificate, *x509.Certificate, ed25519.PrivateKey) {
		t.Helper()
		pub, key, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		serial++
		tmpl := &x509.Certificate{
			SerialNumber:          big.NewInt(serial),
			NotBefore:             now.Add(-time.Hour),
			NotAfter:              now.Add(time.Hour),
			BasicConstraintsValid: true,
			KeyUsage:              x509.KeyUsageDigitalSignature,
		}
		if parent == nil {
			tmpl.IsCA = true
			tmpl.KeyUsage |= x509.KeyUsageCertSign
			parent, signer = tmpl, key
		} else {
			uri, err := id.URI()
			if err != nil {
				t.Fatal(err)
			}
			usage := x509.ExtKeyUsageServerAuth
			if id.Role == RoleReconciler {
				usage = x509.ExtKeyUsageClientAuth
			}
			tmpl.ExtKeyUsage = []x509.ExtKeyUsage{usage}
			tmpl.IPAddresses = []net.IP{net.IPv4(127, 0, 0, 1)}
			tmpl.URIs = []*url.URL{uri}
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

func certPin(c tls.Certificate) PeerPin { return sha256.Sum256(c.Certificate[0]) }

func TestTCPPeerEnrollmentAndIdentityBinding(t *testing.T) {
	issue := fixtureIssuer(t)
	_, ca, key := issue(nil, nil, PeerIdentity{})
	roots := x509.NewCertPool()
	roots.AddCert(ca)

	deployment := uuid.New()
	otherDeployment := uuid.New()
	member := uuid.New()
	otherMember := uuid.New()
	scope := Scope{Deployment: deployment, Member: member}

	broker, _, _ := issue(ca, key, BrokerIdentity(deployment, member))
	wrongMemberBroker, _, _ := issue(ca, key, BrokerIdentity(deployment, otherMember))
	wrongDeployBroker, _, _ := issue(ca, key, BrokerIdentity(otherDeployment, member))
	reconciler, _, _ := issue(ca, key, ReconcilerIdentity(deployment))
	rotated, _, _ := issue(ca, key, ReconcilerIdentity(deployment))
	foreign, _, _ := issue(ca, key, ReconcilerIdentity(deployment))
	wrongDeployReconciler, _, _ := issue(ca, key, ReconcilerIdentity(otherDeployment))

	for _, tt := range []struct {
		name                   string
		serverCert             tls.Certificate
		serverScope            Scope
		clientCert             tls.Certificate
		clientScope            Scope
		serverPins, clientPins []PeerPin
		want                   bool
	}{
		{"enrolled", broker, scope, reconciler, scope, []PeerPin{certPin(reconciler)}, []PeerPin{certPin(broker)}, true},
		{"wrong broker pin", broker, scope, reconciler, scope, []PeerPin{certPin(reconciler)}, []PeerPin{certPin(foreign)}, false},
		{"foreign reconciler pin", broker, scope, foreign, scope, []PeerPin{certPin(reconciler)}, []PeerPin{certPin(broker)}, false},
		{"rotation overlap", broker, scope, rotated, scope, []PeerPin{certPin(reconciler), certPin(rotated)}, []PeerPin{certPin(broker)}, true},
		{"removed credential", broker, scope, reconciler, scope, []PeerPin{certPin(rotated)}, []PeerPin{certPin(broker)}, false},
		{"wrong member identity even if pinned", wrongMemberBroker, Scope{Deployment: deployment, Member: otherMember}, reconciler, scope, []PeerPin{certPin(reconciler)}, []PeerPin{certPin(wrongMemberBroker)}, false},
		{"wrong deployment on server even if pinned", wrongDeployBroker, Scope{Deployment: otherDeployment, Member: member}, reconciler, scope, []PeerPin{certPin(reconciler)}, []PeerPin{certPin(wrongDeployBroker)}, false},
		{"wrong deployment on client even if pinned", broker, scope, wrongDeployReconciler, Scope{Deployment: otherDeployment, Member: member}, []PeerPin{certPin(wrongDeployReconciler)}, []PeerPin{certPin(broker)}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			session := uuid.New()
			srv := httptest.NewUnstartedServer(TCPHandler(tcpTestHandler{hub: NewScopedStatusHub(session, tt.serverScope)}))
			tlsCfg, err := TCPTLSConfig(tt.serverScope, tt.serverCert, roots, tt.serverPins)
			if err != nil {
				t.Fatal(err)
			}
			srv.TLS = tlsCfg
			srv.StartTLS()
			t.Cleanup(srv.Close)

			c, err := NewTCPClient(srv.URL, tt.clientScope, tt.clientCert, roots, tt.clientPins)
			if err != nil {
				if tt.want {
					t.Fatalf("unexpected client error: %v", err)
				}
				return
			}
			t.Cleanup(c.Close)
			status, err := c.GetStatus(t.Context())
			if tt.want && (err != nil || status.GetSession() != session.String() || !scope.Matches(status.GetScope())) {
				t.Fatalf("unexpected status %v: %v", status, err)
			}
			if !tt.want && err == nil {
				t.Fatal("unenrolled or mismatched peer was accepted")
			}
		})
	}
}

func TestTCPRejectsPlaintextAndUnsupportedWireVersions(t *testing.T) {
	issue := fixtureIssuer(t)
	_, ca, key := issue(nil, nil, PeerIdentity{})
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	deployment, member := uuid.New(), uuid.New()
	scope := Scope{Deployment: deployment, Member: member}
	broker, _, _ := issue(ca, key, BrokerIdentity(deployment, member))
	reconciler, _, _ := issue(ca, key, ReconcilerIdentity(deployment))

	// Plaintext http:// origin is rejected by NewTCPClient.
	if _, err := NewTCPClient("http://127.0.0.1:8443", scope, reconciler, roots, []PeerPin{certPin(broker)}); err == nil {
		t.Fatal("accepted plaintext HTTP origin")
	}

	session := uuid.New()
	srv := httptest.NewUnstartedServer(TCPHandler(tcpTestHandler{hub: NewScopedStatusHub(session, scope)}))
	tlsCfg, err := TCPTLSConfig(scope, broker, roots, []PeerPin{certPin(reconciler)})
	if err != nil {
		t.Fatal(err)
	}
	srv.TLS = tlsCfg
	srv.StartTLS()
	t.Cleanup(srv.Close)

	// Plaintext HTTP against TLS 1.3 listener fails.
	plainURL := strings.Replace(srv.URL, "https://", "http://", 1)
	if resp, err := (&http.Client{Timeout: 2 * time.Second}).Post(plainURL+"/incusops.brokercontrol.v1.BrokerControl/GetStatus", "application/json", strings.NewReader("{}")); err == nil {
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			t.Fatal("plaintext request succeeded against TLS listener")
		}
	}

	// Build a raw mTLS client to test missing/unsupported wire versions and unknown service version paths.
	trust, err := NewPeerTrust(ReconcilerIdentity(deployment), BrokerIdentity(deployment, member), reconciler, roots, []PeerPin{certPin(broker)})
	if err != nil {
		t.Fatal(err)
	}
	clientTLS, err := trust.ClientTLSConfig()
	if err != nil {
		t.Fatal(err)
	}
	rawHTTP := &http.Client{Transport: &http.Transport{TLSClientConfig: clientTLS}, Timeout: 2 * time.Second}

	for _, tc := range []struct {
		name    string
		path    string
		version string
	}{
		{"missing wire version header", "/incusops.brokercontrol.v1.BrokerControl/GetStatus", ""},
		{"unsupported wire version header", "/incusops.brokercontrol.v1.BrokerControl/GetStatus", "2"},
		{"unsupported wire service version path", "/incusops.brokercontrol.v2.BrokerControl/GetStatus", WireVersion},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+tc.path, strings.NewReader("{}"))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/json")
			if tc.version != "" {
				req.Header.Set(WireVersionHeader, tc.version)
			}
			resp, err := rawHTTP.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				t.Fatalf("expected rejection for %s, got 200", tc.name)
			}
		})
	}

	// Valid client reaches reserved PushMaterial RPC on the same endpoint and observes CodeUnimplemented.
	client, err := NewTCPClientWithTrust(srv.URL, trust)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	_, err = client.PushMaterial(t.Context(), &pb.PushMaterialRequest{Session: session.String(), Binding: "b1"})
	if connect.CodeOf(err) != connect.CodeUnimplemented {
		t.Fatalf("expected CodeUnimplemented for reserved PushMaterial, got %v", err)
	}
}

func TestPeerRotationOverlapThenRejectOldPinWithoutChangingEpoch(t *testing.T) {
	issue := fixtureIssuer(t)
	_, ca, key := issue(nil, nil, PeerIdentity{})
	roots := x509.NewCertPool()
	roots.AddCert(ca)

	deployment, member, epoch, session := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	scope := Scope{Deployment: deployment, Member: member}

	brokerOld, _, _ := issue(ca, key, BrokerIdentity(deployment, member))
	brokerNew, _, _ := issue(ca, key, BrokerIdentity(deployment, member))
	recOld, _, _ := issue(ca, key, ReconcilerIdentity(deployment))
	recNew, _, _ := issue(ca, key, ReconcilerIdentity(deployment))

	serverTrust, err := NewPeerTrust(BrokerIdentity(deployment, member), ReconcilerIdentity(deployment), brokerOld, roots, []PeerPin{certPin(recOld)})
	if err != nil {
		t.Fatal(err)
	}
	hub := NewScopedStatusHub(session, scope)
	rev := policy.Revision{Epoch: epoch, Generation: 1, Hash: strings.Repeat("a", 64)}
	now := time.Now()
	hub.Publish(session, rev, policy.Ack{Version: policy.Version, Revision: rev, Ready: []string{}, RefreshedAt: now}, policy.RefreshReport{}, nil, now)

	srv := httptest.NewUnstartedServer(TCPHandlerWithTrust(tcpTestHandler{hub: hub}, serverTrust))
	srv.TLS, err = TCPTLSConfigWithTrust(serverTrust)
	if err != nil {
		t.Fatal(err)
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	clientTrust, err := NewPeerTrust(ReconcilerIdentity(deployment), BrokerIdentity(deployment, member), recOld, roots, []PeerPin{certPin(brokerOld)})
	if err != nil {
		t.Fatal(err)
	}
	client, err := NewTCPClientWithTrust(srv.URL, clientTrust)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)

	// Baseline: old certs work and epoch matches.
	status, err := client.GetStatus(t.Context())
	if err != nil || status.GetAccepted().GetEpoch() != epoch.String() {
		t.Fatalf("baseline status failed: %v %v", status, err)
	}

	// Step 1 (Overlap): allow both old and new pins on both sides.
	if err := serverTrust.UpdatePins([]PeerPin{certPin(recOld), certPin(recNew)}); err != nil {
		t.Fatal(err)
	}
	if err := clientTrust.UpdatePins([]PeerPin{certPin(brokerOld), certPin(brokerNew)}); err != nil {
		t.Fatal(err)
	}
	// Old identities still work during overlap.
	if _, err := client.GetStatus(t.Context()); err != nil {
		t.Fatalf("old cert failed during overlap: %v", err)
	}

	// Step 2 (Switch): present new broker and reconciler certificates.
	if err := serverTrust.UpdateIdentity(brokerNew, roots); err != nil {
		t.Fatal(err)
	}
	if err := clientTrust.UpdateIdentity(recNew, roots); err != nil {
		t.Fatal(err)
	}
	status, err = client.GetStatus(t.Context())
	if err != nil || status.GetAccepted().GetEpoch() != epoch.String() {
		t.Fatalf("rotated cert failed during overlap: %v %v", status, err)
	}

	// Step 3 (Remove old pins): only new pins remain; old CA-valid certs are rejected.
	if err := serverTrust.UpdatePins([]PeerPin{certPin(recNew)}); err != nil {
		t.Fatal(err)
	}
	if err := clientTrust.UpdatePins([]PeerPin{certPin(brokerNew)}); err != nil {
		t.Fatal(err)
	}
	status, err = client.GetStatus(t.Context())
	if err != nil || status.GetAccepted().GetEpoch() != epoch.String() {
		t.Fatalf("new cert failed after old pin removal: %v %v", status, err)
	}

	// Old reconciler cert is now rejected even though it is still CA-valid.
	staleClient, err := NewTCPClient(srv.URL, scope, recOld, roots, []PeerPin{certPin(brokerNew)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(staleClient.Close)
	if _, err := staleClient.GetStatus(t.Context()); err == nil {
		t.Fatal("removed reconciler pin was still accepted")
	}

	// Old broker cert is rejected by client if server rolls back to it.
	if err := serverTrust.UpdateIdentity(brokerOld, roots); err != nil {
		t.Fatal(err)
	}
	client.Close()
	if _, err := client.GetStatus(t.Context()); err == nil {
		t.Fatal("removed broker pin was still accepted")
	}
}

func TestMemberClientsDoNotSharePeerPinsOrFallback(t *testing.T) {
	issue := fixtureIssuer(t)
	_, ca, key := issue(nil, nil, PeerIdentity{})
	roots := x509.NewCertPool()
	roots.AddCert(ca)

	deployment := uuid.New()
	a, b := uuid.New(), uuid.New()
	first, second := PeerPin{1}, PeerPin{2}
	identity, _, _ := issue(ca, key, ReconcilerIdentity(deployment))

	peers := []MemberPeer{
		{Deployment: deployment, Enrollment: a, Epoch: uuid.New(), Origin: "https://node-a.example", Pins: []PeerPin{first}},
		{Deployment: deployment, Enrollment: b, Epoch: uuid.New(), Origin: "https://node-b.example", Pins: []PeerPin{first}},
	}
	if _, err := NewMemberClients(deployment, identity, roots, peers); err == nil {
		t.Fatal("accepted a shared broker pin")
	}
	peers[1].Pins = []PeerPin{second}
	clients, err := NewMemberClients(deployment, identity, roots, peers)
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
	if _, err := NewMemberClients(deployment, identity, roots, peers); err == nil {
		t.Fatal("accepted shared broker epoch")
	}
	peers[1].Epoch = uuid.New()
	peers[1].Deployment = uuid.New()
	if _, err := NewMemberClients(deployment, identity, roots, peers); err == nil {
		t.Fatal("accepted mismatched deployment in member peer")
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
	_, ca, key := issue(nil, nil, PeerIdentity{})
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	deployment := uuid.New()
	identity, _, _ := issue(ca, key, ReconcilerIdentity(deployment))
	peers := make([]MemberPeer, 2)
	handlers := make([]*memberTestBroker, 2)
	servers := make([]*httptest.Server, 2)
	for i := range peers {
		member := uuid.New()
		scope := Scope{Deployment: deployment, Member: member}
		cert, _, _ := issue(ca, key, BrokerIdentity(deployment, member))
		epoch := uuid.New()
		session := uuid.New()
		handler := &memberTestBroker{tcpTestHandler: tcpTestHandler{hub: NewScopedStatusHub(session, scope)}, epoch: epoch, session: session}
		srv := httptest.NewUnstartedServer(TCPHandler(handler))
		tlsCfg, err := TCPTLSConfig(scope, cert, roots, []PeerPin{certPin(identity)})
		if err != nil {
			t.Fatal(err)
		}
		srv.TLS = tlsCfg
		srv.StartTLS()
		t.Cleanup(srv.Close)
		handlers[i] = handler
		servers[i] = srv
		peers[i] = MemberPeer{Deployment: deployment, Enrollment: member, Epoch: epoch, Origin: srv.URL, Pins: []PeerPin{certPin(cert)}}
	}
	clients, err := NewMemberClients(deployment, identity, roots, peers)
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
	if b.hub.Scope().Valid() && !b.hub.Scope().Matches(req.GetScope()) {
		return nil, connect.NewError(connect.CodePermissionDenied, "broker scope mismatch")
	}
	snapshot, err := policy.DecodeBundle(req.CanonicalBundle)
	if err != nil || snapshot.Revision.Epoch != b.epoch {
		return nil, errors.New("incorrect fixture policy")
	}
	b.writes.Add(1)
	now := time.Now()
	b.hub.Publish(b.session, snapshot.Revision, policy.Ack{Version: policy.Version, Revision: snapshot.Revision, Ready: []string{}, RefreshedAt: now}, policy.RefreshReport{}, nil, now)
	return &pb.PolicyReceipt{Accepted: Revision(snapshot.Revision)}, nil
}

func TestEstablishedKeepAliveRejectedAfterPinRemoval(t *testing.T) {
	issue := fixtureIssuer(t)
	_, ca, key := issue(nil, nil, PeerIdentity{})
	roots := x509.NewCertPool()
	roots.AddCert(ca)

	deployment, member, session := uuid.New(), uuid.New(), uuid.New()
	scope := Scope{Deployment: deployment, Member: member}
	brokerCert, _, _ := issue(ca, key, BrokerIdentity(deployment, member))
	recOld, _, _ := issue(ca, key, ReconcilerIdentity(deployment))
	recNew, _, _ := issue(ca, key, ReconcilerIdentity(deployment))

	serverTrust, err := NewPeerTrust(BrokerIdentity(deployment, member), ReconcilerIdentity(deployment), brokerCert, roots, []PeerPin{certPin(recOld)})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(TCPHandlerWithTrust(tcpTestHandler{hub: NewScopedStatusHub(session, scope)}, serverTrust))
	srv.TLS, err = TCPTLSConfigWithTrust(serverTrust)
	if err != nil {
		t.Fatal(err)
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	client, err := NewTCPClient(srv.URL, scope, recOld, roots, []PeerPin{certPin(brokerCert)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)

	// Establish a live keep-alive connection.
	if _, err := client.GetStatus(t.Context()); err != nil {
		t.Fatalf("initial request failed: %v", err)
	}
	// Remove old reconciler pin on the server WITHOUT closing the client's keep-alive pool.
	if err := serverTrust.UpdatePins([]PeerPin{certPin(recNew)}); err != nil {
		t.Fatal(err)
	}
	// Immediate next RPC over the established connection must be rejected.
	if _, err := client.GetStatus(t.Context()); err == nil {
		t.Fatal("removed reconciler pin continued to succeed over established keep-alive connection")
	}
}

func TestClientRootCARotation(t *testing.T) {
	issue := fixtureIssuer(t)
	_, ca1, key1 := issue(nil, nil, PeerIdentity{})
	roots1 := x509.NewCertPool()
	roots1.AddCert(ca1)
	_, ca2, key2 := issue(nil, nil, PeerIdentity{})
	roots2 := x509.NewCertPool()
	roots2.AddCert(ca2)

	deployment, member, session := uuid.New(), uuid.New(), uuid.New()
	scope := Scope{Deployment: deployment, Member: member}
	broker1, _, _ := issue(ca1, key1, BrokerIdentity(deployment, member))
	rec1, _, _ := issue(ca1, key1, ReconcilerIdentity(deployment))
	broker2, _, _ := issue(ca2, key2, BrokerIdentity(deployment, member))
	rec2, _, _ := issue(ca2, key2, ReconcilerIdentity(deployment))

	serverTrust, err := NewPeerTrust(BrokerIdentity(deployment, member), ReconcilerIdentity(deployment), broker1, roots1, []PeerPin{certPin(rec1)})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(TCPHandlerWithTrust(tcpTestHandler{hub: NewScopedStatusHub(session, scope)}, serverTrust))
	srv.TLS, err = TCPTLSConfigWithTrust(serverTrust)
	if err != nil {
		t.Fatal(err)
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	clientTrust, err := NewPeerTrust(ReconcilerIdentity(deployment), BrokerIdentity(deployment, member), rec1, roots1, []PeerPin{certPin(broker1)})
	if err != nil {
		t.Fatal(err)
	}
	client, err := NewTCPClientWithTrust(srv.URL, clientTrust)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)

	if _, err := client.GetStatus(t.Context()); err != nil {
		t.Fatalf("CA1 request failed: %v", err)
	}

	// Rotate both sides to a completely new CA root pool on the existing transport.
	if err := serverTrust.Update(broker2, roots2, []PeerPin{certPin(rec2)}); err != nil {
		t.Fatal(err)
	}
	if err := clientTrust.Update(rec2, roots2, []PeerPin{certPin(broker2)}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.GetStatus(t.Context()); err != nil {
		t.Fatalf("CA2 rotated request failed on existing client: %v", err)
	}

	// Re-presenting CA1 broker cert must fail even if its pin were added, because CA1 is no longer in roots2.
	if err := clientTrust.UpdatePins([]PeerPin{certPin(broker1), certPin(broker2)}); err != nil {
		t.Fatal(err)
	}
	if err := serverTrust.UpdateIdentity(broker1, roots2); err != nil {
		t.Fatal(err)
	}
	client.Close()
	if _, err := client.GetStatus(t.Context()); err == nil {
		t.Fatal("broker signed by removed CA1 was accepted after root rotation")
	}
}
