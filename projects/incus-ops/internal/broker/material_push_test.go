//go:build linux || darwin

package broker

import (
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	"github.com/sphr2k/incus-ops/internal/brokercontrol"
	"github.com/sphr2k/incus-ops/internal/policy"
)

func materializeUnix(t *testing.T, socketDir, id string) (int, policy.Resolution) {
	t.Helper()
	resp, err := policyUnixClient(t, socketDir, id).Post("http://unix"+policy.MaterializePath, "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatalf("materialize request failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	var got policy.Resolution
	if resp.StatusCode == http.StatusOK {
		if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
			t.Fatal(err)
		}
	}
	return resp.StatusCode, got
}

func TestPushMaterialDeliveryRetryCoherentReplacementAndLive(t *testing.T) {
	caCert, _, caKey := issueBrokerTestCert(t, nil, nil, 1, brokercontrol.PeerIdentity{})
	roots := x509.NewCertPool()
	roots.AddCert(caCert)

	deployment, member := uuid.New(), uuid.New()
	scope := brokercontrol.Scope{Deployment: deployment, Member: member}
	serverCert, serverIdentity, _ := issueBrokerTestCert(t, caCert, caKey, 2, brokercontrol.BrokerIdentity(deployment, member))
	clientCert, clientIdentity, _ := issueBrokerTestCert(t, caCert, caKey, 3, brokercontrol.ReconcilerIdentity(deployment))

	// Push-only broker: no local provider, no credentialsDir, no certExportDir.
	cfg := rpcControlFixture(t)
	cfg.TCPControl = &TCPControlConfig{Scope: scope}
	s := openBroker(t, cfg, nil)
	t.Cleanup(s.close)

	serverTrust, err := brokercontrol.NewPeerTrust(
		brokercontrol.BrokerIdentity(deployment, member),
		brokercontrol.ReconcilerIdentity(deployment),
		serverIdentity, roots, []brokercontrol.PeerPin{sha256.Sum256(clientCert.Raw)},
	)
	if err != nil {
		t.Fatal(err)
	}
	serverTLS, err := brokercontrol.TCPTLSConfigWithTrust(serverTrust)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	hub := brokercontrol.NewScopedStatusHub(s.session, scope)
	stop := s.serveControl(t.Context(), brokercontrol.TCPHandlerWithTrust(&rpcControl{StatusHub: hub, s: s}, serverTrust), tls.NewListener(listener, serverTLS))
	t.Cleanup(stop)

	client, err := brokercontrol.NewTCPClient("https://"+listener.Addr().String(), scope, clientIdentity, roots, []brokercontrol.PeerPin{sha256.Sum256(serverCert.Raw)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)

	record := policy.Binding{
		ID:              bindingA,
		ResourceID:      uuid.New(),
		Project:         "example",
		Instance:        "gateway",
		Provider:        policy.Doppler,
		Env:             map[string]string{"APP_TOKEN": "APP_TOKEN"},
		Files:           map[string]string{"/run/secrets/tls.crt": "TLS_CHAIN", "/run/secrets/tls.key": "TLS_KEY"},
		FileActivations: map[string]string{"/run/secrets/tls.crt": policy.ActivationLive, "/run/secrets/tls.key": policy.ActivationLive},
	}
	data, rev := rpcBundle(t, cfg, 1, record)
	if err := client.ApplyPolicy(t.Context(), data, rev); err != nil {
		t.Fatal(err)
	}

	// Policy ACK is ready, but material readiness is independently false before push.
	status, err := client.GetStatus(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := brokercontrol.ScopedAck(status, scope, rev, time.Now(), time.Minute); err != nil {
		t.Fatalf("policy ACK should be ready: %v", err)
	}
	if _, err := brokercontrol.ConfirmMaterial(status, scope, rev, s.session, record.ID, record.ResourceID, "gen-1", time.Now(), time.Minute); err == nil {
		t.Fatal("material readiness reported true before PushMaterial")
	}
	// Local socket fails closed when no material has been pushed.
	if code, _ := resolveUnix(t, cfg.SocketDir, record.ID); code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 before material push, got %d", code)
	}

	now := time.Now().UTC().Truncate(time.Millisecond)
	secretEnvV1 := "synthetic-secret-env-v1"
	secretCertV1 := "synthetic-cert-chain-v1"
	secretKeyV1 := "synthetic-private-key-v1"
	bundleV1 := brokercontrol.MaterialBundle{
		Revision:           rev,
		Session:            s.session,
		Binding:            record.ID,
		Incarnation:        record.ResourceID,
		MaterialRevision:   1,
		MaterialGeneration: "gen-1",
		IssuedAt:           now.Add(-time.Second),
		FreshUntil:         now.Add(10 * time.Minute),
		Env:                map[string]string{"APP_TOKEN": secretEnvV1},
		Files:              map[string]string{"/run/secrets/tls.crt": secretCertV1, "/run/secrets/tls.key": secretKeyV1},
		Certificates:       policy.CertificateGenerations{Live: map[string]string{"gateway": "cert-1"}},
	}

	// Reject partial delivery (missing tls.key), extra destination, wrong incarnation, wrong session, expired.
	partial := bundleV1
	partial.Files = map[string]string{"/run/secrets/tls.crt": secretCertV1}
	if err := client.PushMaterialBundle(t.Context(), partial); err == nil {
		t.Fatal("accepted partial material bundle")
	}
	extra := bundleV1
	extra.Env = map[string]string{"APP_TOKEN": secretEnvV1, "EXTRA": "nope"}
	if err := client.PushMaterialBundle(t.Context(), extra); err == nil {
		t.Fatal("accepted unauthorized extra env destination")
	}
	wrongInc := bundleV1
	wrongInc.Incarnation = uuid.New()
	if err := client.PushMaterialBundle(t.Context(), wrongInc); err == nil {
		t.Fatal("accepted wrong workload incarnation")
	}
	wrongSession := bundleV1
	wrongSession.Session = uuid.New()
	if err := client.PushMaterialBundle(t.Context(), wrongSession); err == nil {
		t.Fatal("accepted stale/wrong session")
	}
	expired := bundleV1
	expired.IssuedAt = now.Add(-2 * time.Minute)
	expired.FreshUntil = now.Add(-time.Minute)
	if err := client.PushMaterialBundle(t.Context(), expired); err == nil {
		t.Fatal("accepted already-expired material bundle")
	}

	// No partial readiness after rejected pushes.
	status, err = client.GetStatus(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(status.GetMaterial()) != 0 {
		t.Fatalf("rejected pushes left material status: %v", status.GetMaterial())
	}

	// Valid push installs atomically.
	if err := client.PushMaterialBundle(t.Context(), bundleV1); err != nil {
		t.Fatalf("valid PushMaterial failed: %v", err)
	}
	// Exact retry is idempotent.
	if err := client.PushMaterialBundle(t.Context(), bundleV1); err != nil {
		t.Fatalf("idempotent retry failed: %v", err)
	}
	// Conflicting retry (extended freshness or different value at same revision) is rejected.
	extendFreshness := bundleV1
	extendFreshness.FreshUntil = bundleV1.FreshUntil.Add(time.Hour)
	if err := client.PushMaterialBundle(t.Context(), extendFreshness); err == nil {
		t.Fatal("retry was allowed to extend freshness")
	}
	alteredRetry := bundleV1
	alteredRetry.Env = map[string]string{"APP_TOKEN": "different-value"}
	if err := client.PushMaterialBundle(t.Context(), alteredRetry); err == nil {
		t.Fatal("conflicting retry at same revision was accepted")
	}

	changedEvidence := bundleV1
	changedEvidence.Certificates = policy.CertificateGenerations{Live: map[string]string{"gateway": "cert-2"}}
	if err := client.PushMaterialBundle(t.Context(), changedEvidence); err == nil {
		t.Fatal("retry accepted a different certificate generation at the same material revision")
	}

	// Confirm independent material readiness and absence of secret bytes in status and durable state.
	status, err = client.GetStatus(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	readiness, err := brokercontrol.ConfirmMaterial(status, scope, rev, s.session, record.ID, record.ResourceID, "gen-1", time.Now(), time.Minute)
	if err != nil || !readiness.Ready || readiness.MaterialRevision != 1 || readiness.Certificates.Live["gateway"] != "cert-1" {
		t.Fatalf("ConfirmMaterial failed: readiness=%+v err=%v", readiness, err)
	}
	statusBytes, err := proto.Marshal(status)
	if err != nil {
		t.Fatal(err)
	}
	stateBytes, err := os.ReadFile(filepath.Join(cfg.StateDir, stateFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{secretEnvV1, secretCertV1, secretKeyV1} {
		if bytes.Contains(statusBytes, []byte(secret)) {
			t.Fatalf("secret leaked into BrokerStatus: %s", secret)
		}
		if bytes.Contains(stateBytes, []byte(secret)) {
			t.Fatalf("secret leaked into durable broker state: %s", secret)
		}
	}

	// Local Unix socket serves exact authorized values for both Startup (/v1/resolve) and Live (/v1/materialize).
	if code, got := resolveUnix(t, cfg.SocketDir, record.ID); code != http.StatusOK ||
		len(got.Certificates.Live) != 0 || got.Env["APP_TOKEN"] != secretEnvV1 || got.Files["/run/secrets/tls.crt"] != secretCertV1 || got.Files["/run/secrets/tls.key"] != secretKeyV1 {
		t.Fatalf("unexpected startup resolution: code=%d got=%+v", code, got)
	}
	if code, got := materializeUnix(t, cfg.SocketDir, record.ID); code != http.StatusOK ||
		len(got.Env) != 0 || got.Files["/run/secrets/tls.crt"] != secretCertV1 || got.Files["/run/secrets/tls.key"] != secretKeyV1 {
		t.Fatalf("unexpected live materialization: code=%d got=%+v", code, got)
	}

	// Coherent atomic replacement with gen-2.
	bundleV2 := bundleV1
	bundleV2.MaterialRevision = 2
	bundleV2.MaterialGeneration = "gen-2"
	bundleV2.IssuedAt = now
	bundleV2.FreshUntil = now.Add(20 * time.Minute)
	bundleV2.Env = map[string]string{"APP_TOKEN": "synthetic-secret-env-v2"}
	bundleV2.Files = map[string]string{"/run/secrets/tls.crt": "synthetic-cert-chain-v2", "/run/secrets/tls.key": "synthetic-private-key-v2"}
	if err := client.PushMaterialBundle(t.Context(), bundleV2); err != nil {
		t.Fatalf("coherent replacement failed: %v", err)
	}
	// Older revision is rejected after replacement.
	if err := client.PushMaterialBundle(t.Context(), bundleV1); err == nil {
		t.Fatal("stale material revision 1 was accepted after revision 2")
	}
	// Local socket now serves coherent v2 pair.
	if code, got := resolveUnix(t, cfg.SocketDir, record.ID); code != http.StatusOK ||
		got.Env["APP_TOKEN"] != "synthetic-secret-env-v2" || got.Files["/run/secrets/tls.crt"] != "synthetic-cert-chain-v2" || got.Files["/run/secrets/tls.key"] != "synthetic-private-key-v2" {
		t.Fatalf("expected coherent v2 resolution, got code=%d %+v", code, got)
	}
}

func TestPushMaterialExpiryRestartResyncAndControlPlaneOutage(t *testing.T) {
	caCert, _, caKey := issueBrokerTestCert(t, nil, nil, 1, brokercontrol.PeerIdentity{})
	roots := x509.NewCertPool()
	roots.AddCert(caCert)

	deployment, member := uuid.New(), uuid.New()
	scope := brokercontrol.Scope{Deployment: deployment, Member: member}
	serverCert, serverIdentity, _ := issueBrokerTestCert(t, caCert, caKey, 2, brokercontrol.BrokerIdentity(deployment, member))
	clientCert, clientIdentity, _ := issueBrokerTestCert(t, caCert, caKey, 3, brokercontrol.ReconcilerIdentity(deployment))

	cfg := rpcControlFixture(t)
	cfg.TCPControl = &TCPControlConfig{Scope: scope}
	var clockMu sync.Mutex
	currentTime := time.Now().UTC().Truncate(time.Millisecond)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return currentTime
	}

	start := func(addr string) (*service, func(), string) {
		s := openBroker(t, cfg, nil)
		serverTrust, err := brokercontrol.NewPeerTrust(
			brokercontrol.BrokerIdentity(deployment, member),
			brokercontrol.ReconcilerIdentity(deployment),
			serverIdentity, roots, []brokercontrol.PeerPin{sha256.Sum256(clientCert.Raw)},
		)
		if err != nil {
			t.Fatal(err)
		}
		serverTLS, err := brokercontrol.TCPTLSConfigWithTrust(serverTrust)
		if err != nil {
			t.Fatal(err)
		}
		l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		hub := brokercontrol.NewScopedStatusHub(s.session, scope)
		stopControl := s.serveControl(t.Context(), brokercontrol.TCPHandlerWithTrust(&rpcControl{StatusHub: hub, s: s}, serverTrust), tls.NewListener(l, serverTLS))
		return s, stopControl, l.Addr().String()
	}

	s1, stopControl1, addr := start("127.0.0.1:0")
	client, err := brokercontrol.NewTCPClient("https://"+addr, scope, clientIdentity, roots, []brokercontrol.PeerPin{sha256.Sum256(serverCert.Raw)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)

	record := testRecord(bindingA, "app")
	data, rev := rpcBundle(t, cfg, 1, record)
	if err := client.ApplyPolicy(t.Context(), data, rev); err != nil {
		t.Fatal(err)
	}
	s1.mu.Lock()
	s1.listeners[record.ID].binding.now = nowFn
	s1.mu.Unlock()

	bundle := brokercontrol.MaterialBundle{
		Revision:           rev,
		Session:            s1.session,
		Binding:            record.ID,
		Incarnation:        record.ResourceID,
		MaterialRevision:   1,
		MaterialGeneration: "gen-1",
		IssuedAt:           currentTime.Add(-time.Second),
		FreshUntil:         currentTime.Add(5 * time.Minute),
		Env:                map[string]string{"VALUE": "resident-secret"},
	}
	if err := client.PushMaterialBundle(t.Context(), bundle); err != nil {
		t.Fatal(err)
	}

	// Control-plane interruption: stop control listener, keep broker running.
	// Existing authorized resident material can still be served locally within freshness.
	stopControl1()
	if code, got := resolveUnix(t, cfg.SocketDir, record.ID); code != http.StatusOK || got.Env["VALUE"] != "resident-secret" {
		t.Fatalf("resident material not served during control-plane outage: code=%d got=%+v", code, got)
	}

	// Advance clock past FreshUntil: resident material expires and fails closed locally.
	clockMu.Lock()
	currentTime = bundle.FreshUntil.Add(time.Second)
	clockMu.Unlock()
	if code, _ := resolveUnix(t, cfg.SocketDir, record.ID); code != http.StatusServiceUnavailable {
		t.Fatalf("expired material was still served: code=%d", code)
	}

	// Full broker restart: RAM material is gone, new session requires resync.
	s1.close()
	cfg.InitializeState = false
	s2, stopControl2, _ := start(addr)
	t.Cleanup(func() { stopControl2(); s2.close() })

	// Re-apply existing policy on restart to re-establish local listener.
	if err := client.ApplyPolicy(t.Context(), data, rev); err != nil {
		t.Fatal(err)
	}
	if s2.session == s1.session {
		t.Fatal("restarted broker reused previous session")
	}
	status, err := client.GetStatus(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := brokercontrol.ConfirmMaterial(status, scope, rev, s2.session, record.ID, record.ResourceID, "gen-1", time.Now(), time.Minute); err == nil {
		t.Fatal("restarted broker falsely reported material ready before resync")
	}
	if code, _ := resolveUnix(t, cfg.SocketDir, record.ID); code != http.StatusServiceUnavailable {
		t.Fatalf("restarted broker served missing material: code=%d", code)
	}

	// Resync with fresh session and freshness restores local delivery.
	resyncNow := time.Now().UTC()
	resync := bundle
	resync.Session = s2.session
	resync.MaterialRevision = 2
	resync.MaterialGeneration = "gen-2"
	resync.IssuedAt = resyncNow.Add(-time.Second)
	resync.FreshUntil = resyncNow.Add(10 * time.Minute)
	resync.Env = map[string]string{"VALUE": "resynced-secret"}
	if err := client.PushMaterialBundle(t.Context(), resync); err != nil {
		t.Fatalf("resync after restart failed: %v", err)
	}
	if code, got := resolveUnix(t, cfg.SocketDir, record.ID); code != http.StatusOK || got.Env["VALUE"] != "resynced-secret" {
		t.Fatalf("resynced material not served: code=%d got=%+v", code, got)
	}

	// Durable revocation removes listener and clears RAM material.
	revokedData, rev2 := rpcBundle(t, cfg, 2)
	if err := client.ApplyPolicy(t.Context(), revokedData, rev2); err != nil {
		t.Fatal(err)
	}
	resp, err := policyUnixClient(t, cfg.SocketDir, record.ID).Get("http://unix" + policy.ResolvePath)
	if resp != nil {
		_ = resp.Body.Close()
	}
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("revoked binding socket still reachable: %v", err)
	}
}
