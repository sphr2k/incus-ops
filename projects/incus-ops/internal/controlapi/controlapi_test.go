package controlapi

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/google/uuid"

	controlv1 "github.com/sphr2k/incus-ops/internal/controlapi/wire/v1"
	"github.com/sphr2k/incus-ops/internal/deploymentstatus"
	"github.com/sphr2k/incus-ops/internal/manifest"
)

// issuer is a synthetic OIDC issuer: discovery, JWKS and token minting.
type issuer struct {
	server *httptest.Server
	key    *ecdsa.PrivateKey
	kid    string
}

func newIssuer(t *testing.T) *issuer {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	iss := &issuer{key: key, kid: uuid.NewString()}
	mux := http.NewServeMux()
	iss.server = httptest.NewTLSServer(mux)
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"issuer": iss.server.URL, "jwks_uri": iss.server.URL + "/keys"})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: iss.kid, Algorithm: "ES256", Use: "sig"}}})
	})
	t.Cleanup(iss.server.Close)
	return iss
}

func (i *issuer) mint(t *testing.T, key *ecdsa.PrivateKey, std jwt.Claims, extra map[string]any) string {
	t.Helper()
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: key},
		(&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", i.kid))
	if err != nil {
		t.Fatal(err)
	}
	token, err := jwt.Signed(signer).Claims(std).Claims(extra).Serialize()
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func (i *issuer) claims(audience string, lifetime time.Duration) jwt.Claims {
	now := time.Now()
	return jwt.Claims{Issuer: i.server.URL, Subject: "subject", Audience: jwt.Audience{audience},
		IssuedAt: jwt.NewNumericDate(now), NotBefore: jwt.NewNumericDate(now.Add(-time.Minute)), Expiry: jwt.NewNumericDate(now.Add(lifetime))}
}

func selfSigned(t *testing.T, name string) (tls.Certificate, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, CertificateFingerprint(der)
}

// fakeBackend serves a fixed document and counts triggers.
type fakeBackend struct {
	mu       sync.Mutex
	status   deploymentstatus.Deployment
	triggers int
	journal  []JournalRecord
}

func (f *fakeBackend) Status() (deploymentstatus.Deployment, bool) { return f.status, true }
func (f *fakeBackend) VerifyNative(_ context.Context, status deploymentstatus.Deployment, rev, digest string) deploymentstatus.Condition {
	return status.Evaluate(time.Now(), rev, digest)
}
func (f *fakeBackend) Journal(context.Context) ([]JournalRecord, error) { return f.journal, nil }
func (f *fakeBackend) Trigger(context.Context, bool) (TriggerResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.triggers++
	return TriggerResult{RunID: uint64(f.triggers), Completed: true, SourceFresh: true}, nil
}

func testDocument() deploymentstatus.Deployment {
	return deploymentstatus.Deployment{
		SchemaVersion: deploymentstatus.SchemaVersion, ServerID: uuid.New(), ControllerID: uuid.New(), Project: "example",
		PublishedAt: time.Now().UTC(), ActiveRevision: strings.Repeat("a", 40),
		Resources: []deploymentstatus.Resource{
			{Kind: "Instance", Name: "web", Accepted: true, Reconciliation: deploymentstatus.Condition{State: deploymentstatus.Verified}},
			{Kind: "Instance", Name: "blocked", Reconciliation: deploymentstatus.Condition{State: deploymentstatus.Pending, Reason: "action_pending"}},
			{Kind: "Instance", Name: "kept", Retained: true, Reconciliation: deploymentstatus.Condition{State: deploymentstatus.Verified}},
			{Kind: "Instance", Name: "gone", Observed: deploymentstatus.Observed{State: "Missing"},
				Reconciliation: deploymentstatus.Condition{State: deploymentstatus.Verified, Reason: deploymentstatus.AbsentOrphanReason}},
		},
	}
}

const (
	dexAudience    = "incus-ops"
	githubAudience = "incus-ops-control"
)

type fixture struct {
	url      string
	pin      string
	dex      *issuer
	github   *issuer
	backend  *fakeBackend
	admin    tls.Certificate
	readonly tls.Certificate
	audits   *[]map[string]any
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	dex, github := newIssuer(t), newIssuer(t)
	admin, adminFP := selfSigned(t, "admin")
	readonly, readonlyFP := selfSigned(t, "readonly")
	spec := manifest.ControlAPISpec{
		OIDC: []manifest.ControlOIDCRule{
			{Name: "dex-admins", Issuer: dex.server.URL, Audience: dexAudience, Role: "admin",
				Claims: map[string][]string{"groups": {"platform-admins"}}, DeviceClientID: "incus-ops"},
			{Name: "github-readback", Issuer: github.server.URL, Audience: githubAudience, Role: "readonly",
				Claims: map[string][]string{
					"repository":       {"example/deployment"},
					"ref":              {"refs/heads/main"},
					"job_workflow_ref": {"example/deployment/.github/workflows/readback.yml@refs/heads/main"},
				}},
		},
		ClientCertificates: []manifest.ControlClientCertificate{
			{Name: "break-glass", Fingerprint: adminFP, Role: "admin"},
			{Name: "automation", Fingerprint: readonlyFP, Role: "readonly"},
		},
	}
	client := dex.server.Client()
	// Both issuers' TLS certificates come from httptest's shared root.
	auth, err := NewAuthenticator(spec, client)
	if err != nil {
		t.Fatal(err)
	}
	backend := &fakeBackend{status: testDocument(), journal: []JournalRecord{
		{Kind: "Instance", Name: "web", State: JournalPending, Action: "update"},
		{Kind: "Instance", Name: "gone", State: JournalRetired, Action: "create"},
	}}
	var (
		audits []map[string]any
		mu     sync.Mutex
	)
	audit := func(event map[string]any) { mu.Lock(); audits = append(audits, event); mu.Unlock() }
	hub := NewHub(8)
	identity, pin, err := LoadOrCreateIdentity(t.TempDir(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(NewHandler(NewService(backend, hub, audit), auth, DeviceLogins(spec), audit))
	server.TLS = ServerTLSConfig(identity)
	server.EnableHTTP2 = true
	server.StartTLS()
	t.Cleanup(server.Close)
	return fixture{url: server.URL, pin: pin, dex: dex, github: github, backend: backend, admin: admin, readonly: readonly, audits: &audits}
}

func (f fixture) call(t *testing.T, opts ClientOptions) (error, error) {
	t.Helper()
	opts.URL, opts.Pin = f.url, f.pin
	client, err := NewClient(opts)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, readErr := client.GetStatus(ctx, &controlv1.GetStatusRequest{})
	_, adminErr := client.TriggerReconcile(ctx, &controlv1.TriggerReconcileRequest{})
	return readErr, adminErr
}

func code(err error) connect.Code {
	if err == nil {
		return 0
	}
	var rpc *connect.Error
	if errors.As(err, &rpc) {
		return rpc.Code()
	}
	return connect.CodeUnknown
}

func TestAuthenticationAndRoleMatrix(t *testing.T) {
	f := newFixture(t)
	other, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	untrusted, _ := selfSigned(t, "untrusted")
	github := map[string]any{"repository": "example/deployment", "ref": "refs/heads/main",
		"job_workflow_ref": "example/deployment/.github/workflows/readback.yml@refs/heads/main"}
	with := func(claims map[string]any, key string, value any) map[string]any {
		copied := map[string]any{}
		for k, v := range claims {
			copied[k] = v
		}
		copied[key] = value
		return copied
	}
	token := func(i *issuer, key *ecdsa.PrivateKey, std jwt.Claims, extra map[string]any) ClientOptions {
		raw := i.mint(t, key, std, extra)
		return ClientOptions{Token: func(context.Context) (string, error) { return raw, nil }}
	}
	adminGroups := map[string]any{"groups": []string{"platform-admins", "other"}}
	for _, test := range []struct {
		name            string
		opts            ClientOptions
		read, adminCall connect.Code
	}{
		{"dex admin group", token(f.dex, f.dex.key, f.dex.claims(dexAudience, time.Minute), adminGroups), 0, 0},
		{"github actions readonly", token(f.github, f.github.key, f.github.claims(githubAudience, time.Minute), github), 0, connect.CodePermissionDenied},
		{"mtls admin", ClientOptions{Certificate: &f.admin}, 0, 0},
		{"mtls readonly", ClientOptions{Certificate: &f.readonly}, 0, connect.CodePermissionDenied},
		{"no credential", ClientOptions{}, connect.CodeUnauthenticated, connect.CodeUnauthenticated},
		{"untrusted client certificate", ClientOptions{Certificate: &untrusted}, connect.CodeUnauthenticated, connect.CodeUnauthenticated},
		{"expired token", token(f.dex, f.dex.key, f.dex.claims(dexAudience, -5*time.Minute), adminGroups), connect.CodeUnauthenticated, connect.CodeUnauthenticated},
		{"bad signature", token(f.dex, other, f.dex.claims(dexAudience, time.Minute), adminGroups), connect.CodeUnauthenticated, connect.CodeUnauthenticated},
		{"wrong audience", token(f.dex, f.dex.key, f.dex.claims("incus", time.Minute), adminGroups), connect.CodeUnauthenticated, connect.CodeUnauthenticated},
		{"github token for the dex audience", token(f.github, f.github.key, f.github.claims(dexAudience, time.Minute), github), connect.CodeUnauthenticated, connect.CodeUnauthenticated},
		{"disallowed group", token(f.dex, f.dex.key, f.dex.claims(dexAudience, time.Minute), map[string]any{"groups": []string{"guests"}}), connect.CodePermissionDenied, connect.CodePermissionDenied},
		{"other repository", token(f.github, f.github.key, f.github.claims(githubAudience, time.Minute), with(github, "repository", "attacker/fork")), connect.CodePermissionDenied, connect.CodePermissionDenied},
		{"other ref", token(f.github, f.github.key, f.github.claims(githubAudience, time.Minute), with(github, "ref", "refs/heads/feature")), connect.CodePermissionDenied, connect.CodePermissionDenied},
		{"other workflow", token(f.github, f.github.key, f.github.claims(githubAudience, time.Minute), with(github, "job_workflow_ref", "example/deployment/.github/workflows/other.yml@refs/heads/main")), connect.CodePermissionDenied, connect.CodePermissionDenied},
	} {
		t.Run(test.name, func(t *testing.T) {
			readErr, adminErr := f.call(t, test.opts)
			if code(readErr) != test.read || code(adminErr) != test.adminCall {
				t.Fatalf("read %v (%v), admin %v (%v); want %v, %v", code(readErr), readErr, code(adminErr), adminErr, test.read, test.adminCall)
			}
		})
	}
	unknown := newIssuer(t)
	raw := unknown.mint(t, unknown.key, unknown.claims(dexAudience, time.Minute), adminGroups)
	readErr, _ := f.call(t, ClientOptions{Token: func(context.Context) (string, error) { return raw, nil }})
	if code(readErr) != connect.CodeUnauthenticated {
		t.Fatalf("unknown issuer: %v", readErr)
	}
	if f.backend.triggers != 2 {
		t.Fatalf("only the two admin identities may trigger, got %d", f.backend.triggers)
	}
	for _, event := range *f.audits {
		data, _ := json.Marshal(event)
		if strings.Contains(string(data), "eyJ") || strings.Contains(string(data), "BEGIN") {
			t.Fatalf("audit record carries a credential: %s", data)
		}
	}
}

func TestUnrestrictedRulesAreRejected(t *testing.T) {
	for _, spec := range []manifest.ControlAPISpec{
		{},
		{OIDC: []manifest.ControlOIDCRule{{Name: "open", Issuer: "https://token.actions.githubusercontent.com", Audience: "x", Role: "readonly"}}},
		{OIDC: []manifest.ControlOIDCRule{{Name: "empty", Issuer: "https://issuer.example", Audience: "x", Role: "admin", Claims: map[string][]string{"sub": {}}}}},
		{OIDC: []manifest.ControlOIDCRule{{Name: "role", Issuer: "https://issuer.example", Audience: "x", Role: "owner", Claims: map[string][]string{"sub": {"a"}}}}},
	} {
		if _, err := NewAuthenticator(spec, nil); err == nil {
			t.Fatalf("authenticator accepted %+v", spec)
		}
	}
}

func TestDeviceLoginIsAdvertisedOnUnauthenticated(t *testing.T) {
	f := newFixture(t)
	login, err := DiscoverDeviceLogin(context.Background(), ClientOptions{URL: f.url, Pin: f.pin})
	if err != nil || login.Issuer != f.dex.server.URL || login.ClientID != "incus-ops" || login.Audience != dexAudience {
		t.Fatalf("login %+v, %v", login, err)
	}
}

func TestPinnedClientRejectsOtherServerKey(t *testing.T) {
	f := newFixture(t)
	client, err := NewClient(ClientOptions{URL: f.url, Pin: strings.Repeat("0", 64), Certificate: &f.admin})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.GetStatus(context.Background(), &controlv1.GetStatusRequest{}); err == nil {
		t.Fatal("client trusted a server key it did not pin")
	}
}

func TestStatusQuoAndHistorySeparation(t *testing.T) {
	f := newFixture(t)
	client, err := NewClient(ClientOptions{URL: f.url, Pin: f.pin, Certificate: &f.readonly})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	names := func(req *controlv1.ListResourcesRequest) []string {
		resp, err := client.ListResources(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		var doc deploymentstatus.Deployment
		if err := json.Unmarshal(resp.GetDeploymentJson(), &doc); err != nil {
			t.Fatal(err)
		}
		var result []string
		for _, r := range doc.Resources {
			result = append(result, r.Name)
		}
		return result
	}
	for _, test := range []struct {
		req  *controlv1.ListResourcesRequest
		want string
	}{
		{&controlv1.ListResourcesRequest{}, "web,blocked"},
		{&controlv1.ListResourcesRequest{IncludeRetained: true}, "web,blocked,kept"},
		{&controlv1.ListResourcesRequest{IncludeHistory: true}, "web,blocked,gone"},
		{&controlv1.ListResourcesRequest{Kind: "instance", Name: "blocked"}, "blocked"},
	} {
		if got := strings.Join(names(test.req), ","); got != test.want {
			t.Fatalf("ListResources(%v) = %s, want %s", test.req, got, test.want)
		}
	}
	resp, err := client.GetResource(ctx, &controlv1.GetResourceRequest{Kind: "Instance", Name: "gone"})
	if err != nil || !strings.Contains(string(resp.GetDeploymentJson()), `"gone"`) {
		t.Fatalf("GetResource history record: %v", err)
	}
	if _, err := client.GetResource(ctx, &controlv1.GetResourceRequest{Kind: "Instance", Name: "absent"}); code(err) != connect.CodeNotFound {
		t.Fatalf("GetResource missing: %v", err)
	}
	pending, err := client.ListJournal(ctx, &controlv1.ListJournalRequest{})
	if err != nil || pending.GetPending() != 1 || strings.Contains(string(pending.GetEntriesJson()), JournalRetired) {
		t.Fatalf("ListJournal default: %v %s", err, pending.GetEntriesJson())
	}
	history, err := client.ListJournal(ctx, &controlv1.ListJournalRequest{IncludeHistory: true})
	if err != nil || !strings.Contains(string(history.GetEntriesJson()), JournalRetired) {
		t.Fatalf("ListJournal history: %v", err)
	}
}

func TestServerSideStrictVerification(t *testing.T) {
	f := newFixture(t)
	client, err := NewClient(ClientOptions{URL: f.url, Pin: f.pin, Certificate: &f.readonly})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := client.GetStatus(ctx, &controlv1.GetStatusRequest{ExpectRevision: "main"}); code(err) != connect.CodeInvalidArgument {
		t.Fatalf("invalid expectation accepted: %v", err)
	}
	resp, err := client.GetStatus(ctx, &controlv1.GetStatusRequest{ExpectRevision: strings.Repeat("a", 40), ExpectDigest: "sha256:" + strings.Repeat("b", 64)})
	if err != nil || resp.GetNativeVerification() == nil || resp.GetNativeVerification().GetState() == deploymentstatus.Verified {
		t.Fatalf("incomplete evidence must not verify: %v %v", err, resp.GetNativeVerification())
	}
	plain, err := client.GetStatus(ctx, &controlv1.GetStatusRequest{})
	if err != nil || plain.GetNativeVerification() != nil {
		t.Fatalf("plain status carries a verification: %v", err)
	}
}

func TestEventsDoNotBlockPublishers(t *testing.T) {
	hub := NewHub(4)
	release := make(chan struct{})
	received := make(chan uint64, 64)
	stalled := make(chan struct{}, 2048)
	done := make(chan error, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hub.Publish([]byte(`{"Kind":"first"}`))
	go func() {
		done <- hub.Watch(ctx, 1, true, func(_ Event, dropped uint64) error {
			stalled <- struct{}{}
			<-release // a stalled subscriber
			received <- dropped
			return nil
		})
	}()
	<-stalled // the subscriber holds its first event before anything else is published
	finished := make(chan struct{})
	go func() {
		for i := 0; i < 1000; i++ {
			hub.Publish([]byte(`{"Kind":"source"}`))
		}
		close(finished)
	}()
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("publisher blocked on a stalled subscriber")
	}
	close(release)
	var dropped uint64
	deadline := time.After(5 * time.Second)
	for dropped == 0 {
		select {
		case d := <-received:
			dropped += d
		case <-deadline:
			t.Fatal("stalled subscriber was not told it missed events")
		}
	}
	cancel()
	hub.Publish([]byte(strings.Repeat("x", maxEventBytes+1)))
	events, _, _ := hub.read(0)
	if last := events[len(events)-1]; !strings.Contains(string(last.JSON), "event_omitted") {
		t.Fatalf("oversized event published: %s", last.JSON)
	}
}

func TestWatchEventsStreamsOverTheAPI(t *testing.T) {
	f := newFixture(t)
	client, err := NewClient(ClientOptions{URL: f.url, Pin: f.pin, Certificate: &f.readonly})
	if err != nil {
		t.Fatal(err)
	}
	stream, err := client.WatchEvents(context.Background(), &controlv1.WatchEventsRequest{Tail: 10, NoFollow: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stream.Close() }()
	for {
		_, err := stream.Receive()
		if err != nil {
			if !strings.Contains(err.Error(), "EOF") {
				t.Fatal(err)
			}
			break
		}
	}
}

func TestListenerDisabledWithoutDeclaration(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	if port < 1024 {
		t.Skip("ephemeral port below the accepted range")
	}
	_, fp := selfSigned(t, "admin")
	listener := NewListener(NewService(&fakeBackend{status: testDocument()}, NewHub(0), nil), t.TempDir(), "127.0.0.1", nil)
	defer listener.Close()
	if err := listener.Apply(nil); err != nil {
		t.Fatal(err)
	}
	if conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), time.Second); err == nil {
		_ = conn.Close()
		t.Fatal("listener serves without a declaration")
	}
	spec := &manifest.ControlAPISpec{Port: port, ClientCertificates: []manifest.ControlClientCertificate{{Name: "admin", Fingerprint: fp, Role: "admin"}}}
	if err := listener.Apply(spec); err != nil {
		t.Fatal(err)
	}
	conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), time.Second)
	if err != nil {
		t.Fatalf("listener did not start: %v", err)
	}
	_ = conn.Close()
	if err := listener.Apply(nil); err != nil {
		t.Fatal(err)
	}
	if conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), time.Second); err == nil {
		_ = conn.Close()
		t.Fatal("listener still serves after the declaration was removed")
	}
}

func TestIdentityKeepsItsPin(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	_, first, err := LoadOrCreateIdentity(dir, now)
	if err != nil {
		t.Fatal(err)
	}
	// Near expiry the certificate is reissued for the same key.
	_, second, err := LoadOrCreateIdentity(dir, now.Add(380*24*time.Hour))
	if err != nil || second != first {
		t.Fatalf("pin changed across reissue: %s -> %s (%v)", first, second, err)
	}
}
