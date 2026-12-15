package brokercontrol

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"math/big"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestSelfSignedIdentityIsAPureFunctionOfKeyAndIdentityAndNeverExpires(t *testing.T) {
	deployment, member := uuid.New(), uuid.New()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	id := BrokerIdentity(deployment, member)
	first, firstPEM, err := SelfSignedIdentity(id, key)
	if err != nil {
		t.Fatal(err)
	}
	second, secondPEM, err := SelfSignedIdentity(id, key)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first.Certificate[0], second.Certificate[0]) || !bytes.Equal(firstPEM, secondPEM) {
		t.Fatal("the same key derived two certificates: the pin would change on restart")
	}
	leaf := first.Leaf
	if leaf.NotAfter.Year() != 9999 || leaf.IsCA || len(leaf.URIs) != 1 || id.VerifyCert(leaf) != nil {
		t.Fatalf("self-signed leaf: %+v", leaf)
	}
	pin, err := PinnedCertificate(id, firstPEM)
	if err != nil || pin != PinOf(first.Certificate[0]) {
		t.Fatalf("pin of the published certificate: %v", err)
	}
	// Another member's or role's identity is not this certificate.
	if _, err := PinnedCertificate(BrokerIdentity(deployment, uuid.New()), firstPEM); err == nil {
		t.Fatal("a broker certificate was accepted for another enrollment")
	}
	if _, err := PinnedCertificate(ReconcilerIdentity(deployment), firstPEM); err == nil {
		t.Fatal("a broker certificate was accepted as the reconciler")
	}
	if _, err := PinnedCertificate(id, bytes.Repeat(firstPEM, 2)); err == nil {
		t.Fatal("two certificates were accepted as one")
	}
}

func TestControlKeyIsCreatedOnceWithModeOwnerOnlyAndNeverReplaced(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "key.pem")
	first, err := LoadOrCreateControlKey(path)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("key file: %v, %v", info, err)
	}
	again, err := LoadOrCreateControlKey(path)
	if err != nil || !first.Equal(again) {
		t.Fatalf("a second start did not load the same key: %v", err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadOrCreateControlKey(path); err == nil {
		t.Fatal("a key readable by others was accepted")
	}
	if err := os.WriteFile(filepath.Join(dir, "bad.pem"), []byte("not a key"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadOrCreateControlKey(filepath.Join(dir, "bad.pem")); err == nil {
		t.Fatal("a malformed key was accepted")
	}
	if data, _ := os.ReadFile(filepath.Join(dir, "bad.pem")); string(data) != "not a key" {
		t.Fatal("a malformed key was replaced")
	}
}

func TestPinFileFormatIsCanonical(t *testing.T) {
	a, b := PeerPin{1}, PeerPin{2}
	encoded := EncodePins([]PeerPin{b, a, b})
	pins, err := ParsePins(encoded)
	if err != nil || len(pins) != 2 || pins[0] != a || pins[1] != b {
		t.Fatalf("round trip: %v, %v", pins, err)
	}
	if pins, err := ParsePins(nil); err != nil || len(pins) != 0 {
		t.Fatalf("empty file: %v, %v", pins, err)
	}
	for _, bad := range []string{"xyz\n", strings.Repeat("A", 64) + "\n", strings.Repeat("0", 64) + "\n", "\n"} {
		if _, err := ParsePins([]byte(bad)); err == nil {
			t.Fatalf("accepted pin file %q", bad)
		}
	}
}

// pinnedPair is a broker server and reconciler client trusting each other
// by self-signed pins only.
type pinnedPair struct {
	deployment, member uuid.UUID
	broker, reconciler tls.Certificate
	brokerTrust        *PeerTrust
	pinsFile           string
	server             *httptest.Server
}

func newPinnedPair(t *testing.T) *pinnedPair {
	t.Helper()
	p := &pinnedPair{deployment: uuid.New(), member: uuid.New()}
	var err error
	_, brokerKey, _ := ed25519.GenerateKey(rand.Reader)
	_, reconcilerKey, _ := ed25519.GenerateKey(rand.Reader)
	if p.broker, _, err = SelfSignedIdentity(BrokerIdentity(p.deployment, p.member), brokerKey); err != nil {
		t.Fatal(err)
	}
	if p.reconciler, _, err = SelfSignedIdentity(ReconcilerIdentity(p.deployment), reconcilerKey); err != nil {
		t.Fatal(err)
	}
	p.brokerTrust, err = NewPinnedPeerTrust(BrokerIdentity(p.deployment, p.member), ReconcilerIdentity(p.deployment), p.broker, nil)
	if err != nil {
		t.Fatal(err)
	}
	p.pinsFile = filepath.Join(t.TempDir(), "pins")
	if err := WriteControlFile(p.pinsFile, EncodePins([]PeerPin{PinOf(p.reconciler.Certificate[0])}), 0o444); err != nil {
		t.Fatal(err)
	}
	if _, err := WatchPinsFile(p.brokerTrust, p.pinsFile); err != nil {
		t.Fatal(err)
	}
	hub := NewScopedStatusHub(uuid.New(), Scope{Deployment: p.deployment, Member: p.member})
	p.server = httptest.NewUnstartedServer(TCPHandlerWithTrust(tcpTestHandler{hub: hub}, p.brokerTrust))
	if p.server.TLS, err = TCPTLSConfigWithTrust(p.brokerTrust); err != nil {
		t.Fatal(err)
	}
	p.server.StartTLS()
	t.Cleanup(p.server.Close)
	return p
}

func (p *pinnedPair) client(t *testing.T, identity tls.Certificate, pins ...PeerPin) *MemberClients {
	t.Helper()
	clients, err := NewPinnedMemberClients(p.deployment, identity, []MemberPeer{{
		Deployment: p.deployment, Enrollment: p.member, Epoch: uuid.New(), Origin: p.server.URL, Pins: pins,
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(clients.Close)
	return clients
}

func status(t *testing.T, clients *MemberClients, member uuid.UUID) error {
	t.Helper()
	client, err := clients.ForMember(member)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err = client.GetStatus(ctx)
	return err
}

func TestMutuallyPinnedSelfSignedPeersConnectWithoutACA(t *testing.T) {
	p := newPinnedPair(t)
	brokerPin := PinOf(p.broker.Certificate[0])
	clients := p.client(t, p.reconciler, brokerPin)
	if err := status(t, clients, p.member); err != nil {
		t.Fatalf("pinned peers: %v", err)
	}
	// Without a pin the reconciler accepts no broker.
	if err := status(t, p.client(t, p.reconciler), p.member); err == nil {
		t.Fatal("a broker was accepted before its pin was known")
	}
	// A reconciler the broker's pin file does not name is refused.
	_, other, _ := ed25519.GenerateKey(rand.Reader)
	stranger, _, err := SelfSignedIdentity(ReconcilerIdentity(p.deployment), other)
	if err != nil {
		t.Fatal(err)
	}
	if err := status(t, p.client(t, stranger, brokerPin), p.member); err == nil {
		t.Fatal("an unpinned reconciler was accepted")
	}
	// Clearing the member's pin (unenroll) refuses the broker at once.
	if err := clients.RotateMemberPins(p.member, nil); err != nil {
		t.Fatal(err)
	}
	if err := status(t, clients, p.member); err == nil {
		t.Fatal("a cleared pin still admitted the broker")
	}
}

func TestReplacedPinFileTakesEffectBeforeTheNextRequest(t *testing.T) {
	p := newPinnedPair(t)
	brokerPin := PinOf(p.broker.Certificate[0])
	old := p.client(t, p.reconciler, brokerPin)
	if err := status(t, old, p.member); err != nil {
		t.Fatal(err)
	}
	_, key, _ := ed25519.GenerateKey(rand.Reader)
	next, _, err := SelfSignedIdentity(ReconcilerIdentity(p.deployment), key)
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteControlFile(p.pinsFile, EncodePins([]PeerPin{PinOf(next.Certificate[0])}), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := status(t, p.client(t, next, brokerPin), p.member); err != nil {
		t.Fatalf("the new reconciler key was not accepted after the pin file changed: %v", err)
	}
	// The old key is refused even on its kept-alive connection.
	if err := status(t, old, p.member); err == nil {
		t.Fatal("the replaced reconciler key was still accepted")
	}
	// An unreadable pin file admits nobody.
	// Replace it the way the reconciler does: the file itself is read-only.
	if err := WriteControlFile(p.pinsFile, []byte("garbage"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := status(t, p.client(t, next, brokerPin), p.member); err == nil {
		t.Fatal("a broken pin file admitted the reconciler")
	}
}

func TestPinnedVerificationIgnoresValidityAndChainButNotIdentity(t *testing.T) {
	deployment, member := uuid.New(), uuid.New()
	pub, key, _ := ed25519.GenerateKey(rand.Reader)
	expired := func(id PeerIdentity) tls.Certificate {
		uri, _ := id.URI()
		tmpl := &x509.Certificate{SerialNumber: big.NewInt(7), NotBefore: time.Unix(0, 0), NotAfter: time.Unix(1, 0),
			KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
			BasicConstraintsValid: true, URIs: []*url.URL{uri}}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, key)
		if err != nil {
			t.Fatal(err)
		}
		leaf, _ := x509.ParseCertificate(der)
		return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}
	}
	_, reconcilerKey, _ := ed25519.GenerateKey(rand.Reader)
	reconciler, _, _ := SelfSignedIdentity(ReconcilerIdentity(deployment), reconcilerKey)
	broker := expired(BrokerIdentity(deployment, member))
	pinned, err := NewPinnedPeerTrust(ReconcilerIdentity(deployment), BrokerIdentity(deployment, member), reconciler, []PeerPin{PinOf(broker.Certificate[0])})
	if err != nil {
		t.Fatal(err)
	}
	state := tls.ConnectionState{PeerCertificates: []*x509.Certificate{broker.Leaf}}
	if err := pinned.VerifyConnectionState(state); err != nil {
		t.Fatalf("a pinned certificate past its dates was refused: %v", err)
	}
	// The CA path still checks chain and clock.
	roots := x509.NewCertPool()
	roots.AddCert(broker.Leaf)
	chained, err := NewPeerTrust(ReconcilerIdentity(deployment), BrokerIdentity(deployment, member), reconciler, roots, []PeerPin{PinOf(broker.Certificate[0])})
	if err != nil {
		t.Fatal(err)
	}
	if err := chained.VerifyConnectionState(state); err == nil {
		t.Fatal("the CA path accepted an expired, non-CA certificate")
	}
	// A pinned certificate of another identity is refused.
	foreign, _, _ := SelfSignedIdentity(BrokerIdentity(deployment, uuid.New()), key)
	pinned, _ = NewPinnedPeerTrust(ReconcilerIdentity(deployment), BrokerIdentity(deployment, member), reconciler, []PeerPin{PinOf(foreign.Certificate[0])})
	if err := pinned.VerifyConnectionState(tls.ConnectionState{PeerCertificates: []*x509.Certificate{foreign.Leaf}}); err == nil {
		t.Fatal("a pinned certificate of another enrollment was accepted")
	}
	// More than the one self-signed certificate is refused.
	if err := pinned.VerifyConnectionState(tls.ConnectionState{PeerCertificates: []*x509.Certificate{foreign.Leaf, broker.Leaf}}); err == nil {
		t.Fatal("a chain was accepted on the pinned path")
	}
}
