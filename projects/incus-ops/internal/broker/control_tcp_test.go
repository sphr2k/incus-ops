//go:build linux || darwin

package broker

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
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/brokercontrol"
	pb "github.com/sphr2k/incus-ops/internal/brokercontrol/wire/v1"
	"github.com/sphr2k/incus-ops/internal/policy"
)

func issueBrokerTestCert(t *testing.T, parent *x509.Certificate, signer ed25519.PrivateKey, serial int64, id brokercontrol.PeerIdentity) (*x509.Certificate, tls.Certificate, ed25519.PrivateKey) {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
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
		if id.Role == brokercontrol.RoleReconciler {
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
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return parsed, tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: parsed}, key
}

func TestTCPControlPublishesLocalWorkloadSocket(t *testing.T) {
	caCert, _, caKey := issueBrokerTestCert(t, nil, nil, 1, brokercontrol.PeerIdentity{})
	roots := x509.NewCertPool()
	roots.AddCert(caCert)

	deployment, member := uuid.New(), uuid.New()
	scope := brokercontrol.Scope{Deployment: deployment, Member: member}
	serverCert, serverIdentity, _ := issueBrokerTestCert(t, caCert, caKey, 2, brokercontrol.BrokerIdentity(deployment, member))
	clientCert, clientIdentity, _ := issueBrokerTestCert(t, caCert, caKey, 3, brokercontrol.ReconcilerIdentity(deployment))

	serverTLS, err := brokercontrol.TCPTLSConfig(scope, serverIdentity, roots, []brokercontrol.PeerPin{sha256.Sum256(clientCert.Raw)})
	if err != nil {
		t.Fatal(err)
	}
	cfg := rpcControlFixture(t)
	legacyControlDir := cfg.ControlDir
	cfg.ControlDir = ""
	cfg.TCPControl = &TCPControlConfig{Scope: scope}
	s := openBroker(t, cfg, providerFunc(func(context.Context, []string) (map[string]string, error) {
		return map[string]string{"ALPHA": "synthetic-private"}, nil
	}))
	t.Cleanup(s.close)
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	hub := brokercontrol.NewScopedStatusHub(s.session, scope)
	stop := s.serveControl(t.Context(), brokercontrol.TCPHandler(&rpcControl{StatusHub: hub, s: s}), tls.NewListener(listener, serverTLS), func() {})
	t.Cleanup(stop)

	// No control.sock is created when serving TCP/mTLS.
	if s.controlRoot != nil {
		t.Fatal("TCP control opened a Unix control directory")
	}
	if _, err := os.Lstat(filepath.Join(legacyControlDir, brokercontrol.SocketName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected control.sock alongside TCP listener: %v", err)
	}

	client, err := brokercontrol.NewTCPClient("https://"+listener.Addr().String(), scope, clientIdentity, roots, []brokercontrol.PeerPin{sha256.Sum256(serverCert.Raw)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	record := testRecord(bindingA, "alpha")
	data, rev := rpcBundle(t, cfg, 1, record)
	if err := client.ApplyPolicy(t.Context(), data, rev); err != nil {
		t.Fatal(err)
	}
	status, err := client.GetStatus(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ack, err := brokercontrol.ScopedAck(status, scope, rev, time.Now(), time.Minute)
	if err != nil || ack.Confirm(rev, record.ID, time.Now(), time.Minute) != nil {
		t.Fatalf("binding not ready: %v", err)
	}
	info, err := os.Lstat(filepath.Join(cfg.SocketDir, record.ID, policy.SocketFile))
	if err != nil || info.Mode()&os.ModeSocket == 0 {
		t.Fatalf("workload socket not published: %v", err)
	}
	if code, got := resolveUnix(t, cfg.SocketDir, record.ID); code != http.StatusOK || got.Generation != rev.Generation || got.Env["VALUE"] != "synthetic-private" {
		t.Fatal("workload did not resolve its authorized fixture value")
	}

	// Workload delivery socket must not expose management RPCs.
	workloadRPC, err := policyUnixClient(t, cfg.SocketDir, record.ID).Post(
		"http://unix/incusops.brokercontrol.v1.BrokerControl/GetStatus",
		"application/json",
		strings.NewReader("{}"),
	)
	if err != nil {
		t.Fatal(err)
	}
	_ = workloadRPC.Body.Close()
	if workloadRPC.StatusCode == http.StatusOK {
		t.Fatal("management RPC was reachable from workload socket")
	}

	// PushMaterial RPC rejects incomplete/missing fields with CodeFailedPrecondition/CodeInvalidArgument.
	_, err = client.PushMaterial(t.Context(), &pb.PushMaterialRequest{Session: s.session.String(), Binding: record.ID})
	if connect.CodeOf(err) != connect.CodeInvalidArgument && connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("expected rejection for incomplete PushMaterial, got %v", err)
	}

	data, next := rpcBundle(t, cfg, 2)
	if err := client.ApplyPolicy(t.Context(), data, next); err != nil {
		t.Fatal(err)
	}
	status, err = client.GetStatus(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ack, err = brokercontrol.ScopedAck(status, scope, next, time.Now(), time.Minute)
	if err != nil || len(ack.Ready) != 0 {
		t.Fatalf("revocation not acknowledged: %v", err)
	}
	response, err := policyUnixClient(t, cfg.SocketDir, record.ID).Get("http://unix/v1/resolve")
	if response != nil {
		_ = response.Body.Close()
	}
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("revoked workload socket remained reachable: %v", err)
	}
}

func TestTCPControlStaleSessionFencingAndBoundedReconnect(t *testing.T) {
	caCert, _, caKey := issueBrokerTestCert(t, nil, nil, 1, brokercontrol.PeerIdentity{})
	roots := x509.NewCertPool()
	roots.AddCert(caCert)

	deployment, member := uuid.New(), uuid.New()
	scope := brokercontrol.Scope{Deployment: deployment, Member: member}
	serverCert, serverIdentity, _ := issueBrokerTestCert(t, caCert, caKey, 2, brokercontrol.BrokerIdentity(deployment, member))
	clientCert, clientIdentity, _ := issueBrokerTestCert(t, caCert, caKey, 3, brokercontrol.ReconcilerIdentity(deployment))

	cfg := rpcControlFixture(t)
	startBroker := func(addr string) (*service, func(), string) {
		s := openBroker(t, cfg, providerFunc(func(context.Context, []string) (map[string]string, error) {
			return map[string]string{"ALPHA": "synthetic-private"}, nil
		}))
		hub := brokercontrol.NewScopedStatusHub(s.session, scope)
		serverTLS, err := brokercontrol.TCPTLSConfig(scope, serverIdentity, roots, []brokercontrol.PeerPin{sha256.Sum256(clientCert.Raw)})
		if err != nil {
			t.Fatal(err)
		}
		l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		stop := s.serveControl(t.Context(), brokercontrol.TCPHandler(&rpcControl{StatusHub: hub, s: s}), tls.NewListener(l, serverTLS), func() {})
		return s, func() { stop(); s.close() }, l.Addr().String()
	}

	s1, stop1, addr := startBroker("127.0.0.1:0")
	client, err := brokercontrol.NewTCPClient("https://"+addr, scope, clientIdentity, roots, []brokercontrol.PeerPin{sha256.Sum256(serverCert.Raw)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)

	record := testRecord(bindingA, "alpha")
	record.RefreshInterval = time.Minute
	data, rev := rpcBundle(t, cfg, 1, record)
	if err := client.ApplyPolicy(t.Context(), data, rev); err != nil {
		t.Fatal(err)
	}
	oldSession := s1.session
	if err := client.PrepareStartup(t.Context(), rev, oldSession, record.ID, uuid.New()); err != nil {
		t.Fatalf("initial PrepareStartup failed: %v", err)
	}

	// Start a watch, then restart the broker on the same address to force disconnect + reconnect.
	watchCtx, cancelWatch := context.WithCancel(t.Context())
	defer cancelWatch()
	seen := make(chan string, 4)
	watchDone := make(chan error, 1)
	go func() {
		watchDone <- client.Watch(watchCtx, func(st *pb.BrokerStatus) {
			seen <- st.GetSession()
		})
	}()
	select {
	case got := <-seen:
		if got != oldSession.String() {
			t.Fatalf("watch saw unexpected session %q", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for initial watch snapshot")
	}

	stop1()
	select {
	case err := <-watchDone:
		if err == nil {
			t.Fatal("watch did not return on broker disconnect")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("watch did not terminate on disconnect")
	}

	// Restart broker on same address -> new session (existing durable state).
	cfg.InitializeState = false
	s2, stop2, _ := startBroker(addr)
	t.Cleanup(stop2)
	if err := client.ApplyPolicy(t.Context(), data, rev); err != nil {
		t.Fatalf("re-apply after restart failed: %v", err)
	}
	if s2.session == oldSession {
		t.Fatal("restarted broker reused previous session")
	}

	// Stale-session fencing: old session is rejected for both PrepareStartup and ClaimRefresh.
	if err := client.PrepareStartup(t.Context(), rev, oldSession, record.ID, uuid.New()); err == nil {
		t.Fatal("stale session accepted for PrepareStartup")
	}
	if claimed, err := client.ClaimRefresh(t.Context(), rev, oldSession, record.ID, uuid.New(), uuid.New(), uuid.New()); err == nil || claimed {
		t.Fatalf("stale session accepted for ClaimRefresh: claimed=%v err=%v", claimed, err)
	}

	// Fresh session succeeds after reconnect.
	if err := client.PrepareStartup(t.Context(), rev, s2.session, record.ID, uuid.New()); err != nil {
		t.Fatalf("fresh session PrepareStartup failed after reconnect: %v", err)
	}
}

func TestTCPControlRejectsCredentialOverlapWithWorkloadSocketDir(t *testing.T) {
	caCert, _, caKey := issueBrokerTestCert(t, nil, nil, 1, brokercontrol.PeerIdentity{})
	roots := x509.NewCertPool()
	roots.AddCert(caCert)

	deployment, member := uuid.New(), uuid.New()
	scope := brokercontrol.Scope{Deployment: deployment, Member: member}
	_, serverIdentity, _ := issueBrokerTestCert(t, caCert, caKey, 2, brokercontrol.BrokerIdentity(deployment, member))
	clientCert, _, _ := issueBrokerTestCert(t, caCert, caKey, 3, brokercontrol.ReconcilerIdentity(deployment))

	cfg := rpcControlFixture(t)
	s := openBroker(t, cfg, providerFunc(func(context.Context, []string) (map[string]string, error) { return nil, nil }))
	t.Cleanup(s.close)

	leaked := filepath.Join(cfg.SocketDir, "control.crt")
	if err := os.WriteFile(leaked, []byte("synthetic"), 0o600); err != nil {
		t.Fatal(err)
	}
	hub := brokercontrol.NewScopedStatusHub(s.session, scope)
	_, err := s.startControl(t.Context(), hub, &TCPControlConfig{
		Address:         "127.0.0.1:0",
		Scope:           scope,
		Identity:        serverIdentity,
		ClientRoots:     roots,
		ReconcilerPins:  []brokercontrol.PeerPin{sha256.Sum256(clientCert.Raw)},
		CredentialPaths: []string{leaked},
	})
	if err == nil {
		t.Fatal("accepted control TLS credentials inside workload socket directory")
	}
}
