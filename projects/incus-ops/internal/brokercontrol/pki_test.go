package brokercontrol

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"io/fs"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
)

func openTestPKI(t *testing.T, dir string, deployment uuid.UUID) *ControlPKI {
	t.Helper()
	p, err := OpenControlPKI(dir, deployment, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func stagedFile(t *testing.T, m MemberBrokerTLS, name string) StagedFile {
	t.Helper()
	for _, f := range m.Files {
		if f.Name == name {
			return f
		}
	}
	t.Fatalf("staged file %s missing", name)
	return StagedFile{}
}

func parsePEMCert(t *testing.T, data []byte) *x509.Certificate {
	t.Helper()
	block, _ := pem.Decode(data)
	if block == nil {
		t.Fatal("no PEM certificate")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

// brokerServer serves broker control with the staged TLS volume files of m.
func brokerServer(t *testing.T, srv *httptest.Server, m MemberBrokerTLS, scope Scope) {
	t.Helper()
	identity, err := tls.X509KeyPair(stagedFile(t, m, BrokerTLSCertFile).Data, stagedFile(t, m, BrokerTLSKeyFile).Data)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(stagedFile(t, m, BrokerTLSCAFile).Data) {
		t.Fatal("staged CA is not PEM")
	}
	srv.Config.Handler = TCPHandler(tcpTestHandler{hub: NewScopedStatusHub(uuid.New(), scope)})
	srv.TLS, err = TCPTLSConfig(scope, identity, roots, m.ReconcilerPins)
	if err != nil {
		t.Fatal(err)
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)
}

func TestIssuedBrokerIdentityVerifiesOnlyForItsDeploymentAndMember(t *testing.T) {
	deployment, member, otherMember := uuid.New(), uuid.New(), uuid.New()
	p := openTestPKI(t, t.TempDir(), deployment)
	cred, err := p.Broker(member, "https://10.0.0.5:7443", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	leaf := cred.Certificate.Leaf
	if err := BrokerIdentity(deployment, member).VerifyCert(leaf); err != nil {
		t.Fatalf("own identity rejected: %v", err)
	}
	if BrokerIdentity(deployment, otherMember).VerifyCert(leaf) == nil {
		t.Fatal("broker certificate verified for another member")
	}
	if BrokerIdentity(uuid.New(), member).VerifyCert(leaf) == nil {
		t.Fatal("broker certificate verified for another deployment")
	}
	if ReconcilerIdentity(deployment).VerifyCert(leaf) == nil {
		t.Fatal("broker certificate verified as the reconciler")
	}
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: p.Roots(), DNSName: "10.0.0.5", KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}); err != nil {
		t.Fatalf("broker certificate does not chain for its origin host: %v", err)
	}
	other := openTestPKI(t, t.TempDir(), uuid.New())
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: other.Roots(), KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}); err == nil {
		t.Fatal("broker certificate chains to another deployment's CA")
	}
}

func TestIssuedReconcilerIdentityVerifiesOnlyForItsDeployment(t *testing.T) {
	deployment := uuid.New()
	p := openTestPKI(t, t.TempDir(), deployment)
	cred, err := p.Reconciler(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := ReconcilerIdentity(deployment).VerifyCert(cred.Certificate.Leaf); err != nil {
		t.Fatalf("own identity rejected: %v", err)
	}
	if ReconcilerIdentity(uuid.New()).VerifyCert(cred.Certificate.Leaf) == nil {
		t.Fatal("reconciler certificate verified for another deployment")
	}
	if BrokerIdentity(deployment, uuid.New()).VerifyCert(cred.Certificate.Leaf) == nil {
		t.Fatal("reconciler certificate verified as a broker")
	}
	if _, err := cred.Certificate.Leaf.Verify(x509.VerifyOptions{Roots: p.Roots(), KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		t.Fatalf("reconciler certificate does not chain as a client: %v", err)
	}
}

func TestStagedMemberBrokerTLSConnectsOnlyTheEnrolledMember(t *testing.T) {
	deployment, member, otherMember := uuid.New(), uuid.New(), uuid.New()
	p := openTestPKI(t, t.TempDir(), deployment)
	reconciler, err := p.Reconciler(time.Now())
	if err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewUnstartedServer(nil)
	origin := "https://" + srv.Listener.Addr().String()
	own, err := p.MemberBrokerTLS(member, uuid.New(), origin, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	brokerServer(t, srv, own, Scope{Deployment: deployment, Member: member})

	clients, err := NewMemberClients(deployment, reconciler.Certificate, p.Roots(), []MemberPeer{own.Peer})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(clients.Close)
	client, err := clients.ForMember(member)
	if err != nil {
		t.Fatal(err)
	}
	status, err := client.GetStatus(t.Context())
	if err != nil || !(Scope{Deployment: deployment, Member: member}).Matches(status.GetScope()) {
		t.Fatalf("enrolled member over issued mTLS: %v %v", status, err)
	}

	// Another member's broker at the same origin is not the enrolled member,
	// with its own pins or with the pins of the expected member.
	foreignSrv := httptest.NewUnstartedServer(nil)
	foreignOrigin := "https://" + foreignSrv.Listener.Addr().String()
	foreign, err := p.MemberBrokerTLS(otherMember, uuid.New(), foreignOrigin, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	brokerServer(t, foreignSrv, foreign, Scope{Deployment: deployment, Member: otherMember})
	for name, pins := range map[string][]PeerPin{"expected member pins": own.Peer.Pins, "foreign pins": foreign.Peer.Pins} {
		t.Run(name, func(t *testing.T) {
			peer := own.Peer
			peer.Origin, peer.Pins = foreignOrigin, pins
			clients, err := NewMemberClients(deployment, reconciler.Certificate, p.Roots(), []MemberPeer{peer})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(clients.Close)
			client, _ := clients.ForMember(member)
			if _, err := client.GetStatus(t.Context()); err == nil {
				t.Fatal("another member's broker was accepted as the enrolled member")
			}
		})
	}
}

func TestStagedMemberBrokerTLSRejectsAnotherDeploymentsReconcilerEvenIfPinned(t *testing.T) {
	deployment, member := uuid.New(), uuid.New()
	p := openTestPKI(t, t.TempDir(), deployment)
	own, err := p.MemberBrokerTLS(member, uuid.New(), "https://10.0.0.5:7443", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	reconciler, err := p.Reconciler(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	foreignPKI := openTestPKI(t, t.TempDir(), uuid.New())
	foreign, err := foreignPKI.Reconciler(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	identity, err := tls.X509KeyPair(stagedFile(t, own, BrokerTLSCertFile).Data, stagedFile(t, own, BrokerTLSKeyFile).Data)
	if err != nil {
		t.Fatal(err)
	}
	// Even trusting both CAs and pinning the foreign leaf, the broker binds
	// its peer to the reconciler identity of its own deployment.
	roots := p.Roots()
	roots.AddCert(foreignPKI.ca)
	trust, err := NewPeerTrust(BrokerIdentity(deployment, member), ReconcilerIdentity(deployment), identity, roots, append(slices.Clone(own.ReconcilerPins), foreign.Pin))
	if err != nil {
		t.Fatal(err)
	}
	if err := trust.VerifyConnectionState(tls.ConnectionState{PeerCertificates: []*x509.Certificate{reconciler.Certificate.Leaf}}); err != nil {
		t.Fatalf("own reconciler rejected: %v", err)
	}
	if trust.VerifyConnectionState(tls.ConnectionState{PeerCertificates: []*x509.Certificate{foreign.Certificate.Leaf}}) == nil {
		t.Fatal("broker accepted a reconciler of another deployment")
	}
}

func TestControlCAAndIdentitiesPersistAcrossReload(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "control-pki")
	deployment, member := uuid.New(), uuid.New()
	first := openTestPKI(t, dir, deployment)
	reconciler, err := first.Reconciler(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	broker, err := first.Broker(member, "https://broker.internal:7443", time.Now())
	if err != nil {
		t.Fatal(err)
	}

	second := openTestPKI(t, dir, deployment)
	if !bytes.Equal(first.CAPEM(), second.CAPEM()) || !first.ca.Equal(second.ca) {
		t.Fatal("reload created a different control CA")
	}
	reloadedReconciler, err := second.Reconciler(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	reloadedBroker, err := second.Broker(member, "https://broker.internal:7443", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if reloadedReconciler.Pin != reconciler.Pin || reloadedBroker.Pin != broker.Pin {
		t.Fatal("reload reissued a still valid identity")
	}
	if len(reloadedBroker.Pins) != 1 {
		t.Fatalf("reload opened a rotation overlap: %d pins", len(reloadedBroker.Pins))
	}
}

func TestOpenControlPKIRejectsDirectoryOfAnotherDeployment(t *testing.T) {
	dir := t.TempDir()
	openTestPKI(t, dir, uuid.New())
	if _, err := OpenControlPKI(dir, uuid.New(), time.Now()); err == nil {
		t.Fatal("control PKI of one deployment was reused for another")
	}
}

func TestBrokerIdentityRenewsInsideRenewalWindowWithNewKeyAndSameIdentity(t *testing.T) {
	deployment, member := uuid.New(), uuid.New()
	start := time.Now()
	p := openTestPKI(t, t.TempDir(), deployment)
	origin := "https://10.0.0.5:7443"
	issued, err := p.Broker(member, origin, start)
	if err != nil {
		t.Fatal(err)
	}

	beforeWindow := start.Add(ControlCertValidity - ControlCertRenewBefore - time.Hour)
	kept, err := p.Broker(member, origin, beforeWindow)
	if err != nil {
		t.Fatal(err)
	}
	if kept.Pin != issued.Pin {
		t.Fatal("identity renewed before the renewal window")
	}

	insideWindow := start.Add(ControlCertValidity - ControlCertRenewBefore + time.Hour)
	renewed, err := p.Broker(member, origin, insideWindow)
	if err != nil {
		t.Fatal(err)
	}
	if renewed.Pin == issued.Pin || bytes.Equal(renewed.KeyPEM, issued.KeyPEM) {
		t.Fatal("identity inside the renewal window kept its certificate or key")
	}
	if err := BrokerIdentity(deployment, member).VerifyCert(renewed.Certificate.Leaf); err != nil {
		t.Fatalf("renewed certificate changed identity: %v", err)
	}
	if !renewed.Certificate.Leaf.NotAfter.After(issued.Certificate.Leaf.NotAfter) {
		t.Fatal("renewed certificate does not extend validity")
	}
	if !slices.Equal(renewed.Pins, []PeerPin{renewed.Pin, issued.Pin}) {
		t.Fatal("rotation overlap does not pin the new and the replaced leaf")
	}

	if err := p.RetirePrevious(BrokerIdentity(deployment, member)); err != nil {
		t.Fatal(err)
	}
	closed, err := p.Broker(member, origin, insideWindow)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(closed.Pins, []PeerPin{renewed.Pin}) {
		t.Fatal("retired leaf is still pinned")
	}
}

func TestNeedsRenewalStartsAtRenewBeforeExpiry(t *testing.T) {
	now := time.Now()
	cert := &x509.Certificate{NotBefore: now.Add(-time.Hour), NotAfter: now.Add(ControlCertValidity)}
	threshold := cert.NotAfter.Add(-ControlCertRenewBefore)
	if NeedsRenewal(cert, threshold.Add(-time.Second)) {
		t.Fatal("renewal due before the threshold")
	}
	if !NeedsRenewal(cert, threshold) {
		t.Fatal("renewal not due at the threshold")
	}
	if !NeedsRenewal(cert, cert.NotBefore.Add(-time.Second)) {
		t.Fatal("not yet valid certificate is not renewed")
	}
}

func TestBrokerIdentityReissuedWhenOriginHostChanges(t *testing.T) {
	p := openTestPKI(t, t.TempDir(), uuid.New())
	member := uuid.New()
	first, err := p.Broker(member, "https://10.0.0.5:7443", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	moved, err := p.Broker(member, "https://10.0.0.6:7443", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if moved.Pin == first.Pin || moved.Certificate.Leaf.VerifyHostname("10.0.0.6") != nil {
		t.Fatal("broker identity not reissued for its new origin host")
	}
}

func TestControlPKIFileModes(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "control-pki")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	p := openTestPKI(t, dir, uuid.New())
	member := uuid.New()
	m, err := p.MemberBrokerTLS(member, uuid.New(), "https://10.0.0.5:7443", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []struct {
		path string
		want fs.FileMode
	}{
		{dir, 0o700},
		{filepath.Join(dir, brokersDir), 0o700},
		{filepath.Join(dir, caKeyFile), 0o600},
		{filepath.Join(dir, caCertFile), 0o644},
		{filepath.Join(dir, "reconciler.key"), 0o600},
		{p.brokerBase(member) + keySuffix, 0o600},
		{p.brokerBase(member) + certSuffix, 0o644},
	} {
		info, err := os.Stat(f.path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != f.want {
			t.Errorf("%s has mode %v, want %v", filepath.Base(f.path), info.Mode().Perm(), f.want)
		}
	}
	if stagedFile(t, m, BrokerTLSKeyFile).Mode != 0o600 {
		t.Error("staged broker key is not 0600")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if filepath.Ext(e.Name()) != ".crt" && filepath.Ext(e.Name()) != ".key" && e.Name() != brokersDir {
			t.Errorf("atomic write left %s behind", e.Name())
		}
	}
}
