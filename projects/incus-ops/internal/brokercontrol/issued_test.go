package brokercontrol

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/issuer"
)

func openIssuer(t *testing.T) *issuer.Issuer {
	t.Helper()
	iss, err := issuer.Open(issuer.Config{Dir: t.TempDir(), Name: "control-test", Purpose: issuer.PurposeControl})
	if err != nil {
		t.Fatal(err)
	}
	return iss
}

func leaf(t *testing.T, chainPEM, keyPEM []byte) tls.Certificate {
	t.Helper()
	pair, err := tls.X509KeyPair(chainPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	return pair
}

// Issued control leaves pass identity.go's verification for their own
// deployment and enrollment and fail it for any other.
func TestIssuedControlLeavesVerifyOnlyForTheirDeploymentAndMember(t *testing.T) {
	iss := openIssuer(t)
	deployment, member, otherMember := uuid.New(), uuid.New(), uuid.New()
	creds, err := IssueMemberCredentials(t.Context(), iss, deployment, member, uuid.New(), "https://192.0.2.7:7443")
	if err != nil {
		t.Fatal(err)
	}
	broker := leaf(t, creds.BrokerChainPEM, creds.BrokerKeyPEM).Leaf
	reconciler := creds.Reconciler.Leaf

	if err := BrokerIdentity(deployment, member).VerifyCert(broker); err != nil {
		t.Fatalf("broker leaf rejected for its own enrollment: %v", err)
	}
	if err := ReconcilerIdentity(deployment).VerifyCert(reconciler); err != nil {
		t.Fatalf("reconciler leaf rejected for its own deployment: %v", err)
	}
	for name, check := range map[string]error{
		"broker for another member":         BrokerIdentity(deployment, otherMember).VerifyCert(broker),
		"broker for another deployment":     BrokerIdentity(uuid.New(), member).VerifyCert(broker),
		"reconciler for another deployment": ReconcilerIdentity(uuid.New()).VerifyCert(reconciler),
		"broker leaf as reconciler":         ReconcilerIdentity(deployment).VerifyCert(broker),
		"reconciler leaf as broker":         BrokerIdentity(deployment, member).VerifyCert(reconciler),
	} {
		if check == nil {
			t.Errorf("%s: verification passed", name)
		}
	}
	if len(broker.IPAddresses) != 1 || broker.IPAddresses[0].String() != "192.0.2.7" {
		t.Fatalf("broker leaf does not name its origin host: %v", broker.IPAddresses)
	}
	if creds.Peer.Pins[0] != PeerPin(sha256.Sum256(broker.Raw)) || creds.ReconcilerPins[0] != PeerPin(sha256.Sum256(reconciler.Raw)) {
		t.Fatal("pins do not name the issued leaves")
	}
}

// The issued material is everything both sides need: a reconciler built with
// NewMemberClients reaches a broker serving the issued identity over mTLS,
// and a broker serving another enrollment's identity is refused.
func TestIssuedMemberCredentialsEstablishMutualTLS(t *testing.T) {
	iss := openIssuer(t)
	deployment, member, otherMember := uuid.New(), uuid.New(), uuid.New()

	start := func(t *testing.T, serving uuid.UUID) (MemberCredentials, string) {
		t.Helper()
		srv := httptest.NewUnstartedServer(nil)
		origin := "https://" + srv.Listener.Addr().String()
		creds, err := IssueMemberCredentials(t.Context(), iss, deployment, serving, uuid.New(), origin)
		if err != nil {
			t.Fatal(err)
		}
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM(creds.TrustBundlePEM) {
			t.Fatal("trust bundle holds no root")
		}
		scope := Scope{Deployment: deployment, Member: serving}
		srv.Config.Handler = TCPHandler(tcpTestHandler{hub: NewScopedStatusHub(uuid.New(), scope)})
		srv.TLS, err = TCPTLSConfig(scope, leaf(t, creds.BrokerChainPEM, creds.BrokerKeyPEM), roots, creds.ReconcilerPins)
		if err != nil {
			t.Fatal(err)
		}
		srv.StartTLS()
		t.Cleanup(srv.Close)
		return creds, origin
	}

	_, origin := start(t, member)
	creds, err := IssueMemberCredentials(t.Context(), iss, deployment, member, uuid.New(), origin)
	if err != nil {
		t.Fatal(err)
	}
	clients, err := NewMemberClients(deployment, creds.Reconciler, creds.Roots, []MemberPeer{creds.Peer})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(clients.Close)
	client, err := clients.ForMember(member)
	if err != nil {
		t.Fatal(err)
	}
	status, err := client.GetStatus(t.Context())
	if err != nil {
		t.Fatalf("enrolled broker refused: %v", err)
	}
	if !(Scope{Deployment: deployment, Member: member}).Matches(status.GetScope()) {
		t.Fatalf("status scope = %v", status.GetScope())
	}

	// A broker serving another enrollment's issued identity, with its own
	// pin enrolled, is refused when the reconciler expects this member:
	// chain and pin pass, so only the URI member binding rejects it.
	foreignCreds, foreignOrigin := start(t, otherMember)
	for _, tc := range []struct {
		name       string
		enrollment uuid.UUID
		want       bool
	}{
		{"expected as its own enrollment", otherMember, true},
		{"expected as another enrollment", member, false},
	} {
		peer := foreignCreds.Peer
		peer.Enrollment = tc.enrollment
		foreign, err := NewMemberClients(deployment, creds.Reconciler, creds.Roots, []MemberPeer{peer})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(foreign.Close)
		foreignClient, err := foreign.ForMember(tc.enrollment)
		if err != nil {
			t.Fatal(err)
		}
		if peer.Origin != foreignOrigin || peer.Pins[0] != foreignCreds.Peer.Pins[0] {
			t.Fatal("foreign peer must carry the foreign broker's origin and pin")
		}
		_, err = foreignClient.GetStatus(t.Context())
		if tc.want && err != nil {
			t.Fatalf("%s: refused: %v", tc.name, err)
		}
		if !tc.want && err == nil {
			t.Fatalf("%s: reconciler accepted a broker of another enrollment", tc.name)
		}
	}
}

func TestIssueMemberCredentialsRequiresTheControlIssuer(t *testing.T) {
	general, err := issuer.Open(issuer.Config{Dir: t.TempDir(), Name: "general-test"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := IssueMemberCredentials(t.Context(), general, uuid.New(), uuid.New(), uuid.New(), "https://192.0.2.7:7443"); err == nil {
		t.Fatal("the general issuer minted broker control identities")
	}
	if identityScheme != issuer.ControlURIScheme || identityHost != issuer.ControlURIHost {
		t.Fatal("broker control identities left the issuer's reserved control identity space")
	}
	cfg := ControlIssuerConfig("/ops-certs", uuid.New())
	if cfg.Purpose != issuer.PurposeControl || cfg.Dir != issuer.DirFor("/ops-certs", issuer.PurposeControl) {
		t.Fatalf("control issuer config = %+v", cfg)
	}
}

func TestIssueMemberCredentialsReusesCurrentLeaves(t *testing.T) {
	iss := openIssuer(t)
	deployment, member, epoch := uuid.New(), uuid.New(), uuid.New()
	first, err := IssueMemberCredentials(t.Context(), iss, deployment, member, epoch, "https://broker.internal.test:7443")
	if err != nil {
		t.Fatal(err)
	}
	second, err := IssueMemberCredentials(t.Context(), iss, deployment, member, epoch, "https://broker.internal.test:7443")
	if err != nil {
		t.Fatal(err)
	}
	if first.Peer.Pins[0] != second.Peer.Pins[0] || first.ReconcilerPins[0] != second.ReconcilerPins[0] {
		t.Fatal("repeated issuance replaced current leaves and their pins")
	}
}

func TestIssueMemberCredentialsRejectsNonHTTPSOrigins(t *testing.T) {
	iss := openIssuer(t)
	for _, origin := range []string{"http://192.0.2.7:7443", "https://192.0.2.7:7443/path", "https://user@192.0.2.7", "192.0.2.7:7443"} {
		if _, err := IssueMemberCredentials(t.Context(), iss, uuid.New(), uuid.New(), uuid.New(), origin); err == nil {
			t.Errorf("accepted origin %q", origin)
		}
	}
}
