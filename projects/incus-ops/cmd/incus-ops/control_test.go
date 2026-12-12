package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/sphr2k/incus-ops/internal/controlapi"
	"github.com/sphr2k/incus-ops/internal/deploymentstatus"
	"github.com/sphr2k/incus-ops/internal/manifest"
)

// oidcFixture is a synthetic issuer with discovery, JWKS, device
// authorization and token endpoints.
type oidcFixture struct {
	server    *httptest.Server
	key       *ecdsa.PrivateKey
	refreshes atomic.Int32
	audience  string
	claims    map[string]any
}

func newOIDCFixture(t *testing.T, audience string, claims map[string]any) *oidcFixture {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	f := &oidcFixture{key: key, audience: audience, claims: claims}
	mux := http.NewServeMux()
	f.server = httptest.NewTLSServer(mux)
	t.Cleanup(f.server.Close)
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"issuer": f.server.URL, "jwks_uri": f.server.URL + "/keys",
			"token_endpoint": f.server.URL + "/token", "device_authorization_endpoint": f.server.URL + "/device/code"})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "k1", Algorithm: "ES256", Use: "sig"}}})
	})
	mux.HandleFunc("/device/code", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"device_code": "device", "user_code": "ABCD-EFGH",
			"verification_uri": f.server.URL + "/device", "expires_in": 60, "interval": 1})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.Form.Get("grant_type") == "refresh_token" {
			f.refreshes.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "opaque", "token_type": "bearer", "expires_in": 300,
			"refresh_token": "refresh", "id_token": f.mint(t, time.Minute)})
	})
	return f
}

func (f *oidcFixture) mint(t *testing.T, lifetime time.Duration) string {
	t.Helper()
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: f.key}, (&jose.SignerOptions{}).WithHeader("kid", "k1"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	token, err := jwt.Signed(signer).Claims(jwt.Claims{Issuer: f.server.URL, Subject: "operator", Audience: jwt.Audience{f.audience},
		IssuedAt: jwt.NewNumericDate(now), Expiry: jwt.NewNumericDate(now.Add(lifetime))}).Claims(f.claims).Serialize()
	if err != nil {
		t.Fatal(err)
	}
	return token
}

type cliBackend struct {
	status deploymentstatus.Deployment
}

func (b cliBackend) Status() (deploymentstatus.Deployment, bool) {
	status := b.status
	status.PublishedAt = time.Now().UTC()
	for i := range status.Release.Roles {
		status.Release.Roles[i].ObservedAt = status.PublishedAt
	}
	status.Broker.ObservedAt = status.PublishedAt
	status.Source.VerifiedAt, status.Source.ValidUntil = status.PublishedAt, status.PublishedAt.Add(time.Minute)
	return status, true
}
func (cliBackend) VerifyNative(_ context.Context, status deploymentstatus.Deployment, rev, digest string) deploymentstatus.Condition {
	return status.Evaluate(time.Now(), rev, digest)
}
func (cliBackend) Journal(context.Context) ([]controlapi.JournalRecord, error) {
	return []controlapi.JournalRecord{{Kind: "Instance", Name: "web", State: controlapi.JournalPending, Action: "update"}}, nil
}
func (cliBackend) Trigger(context.Context, bool) (controlapi.TriggerResult, error) {
	return controlapi.TriggerResult{RunID: 7, Completed: true, SourceFresh: true}, nil
}

type cliFixture struct {
	url, pin             string
	clientCert, clientKy string
	dex, github          *oidcFixture
	conf                 string
}

func writeClientCertificate(t *testing.T, dir string) (string, string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "operator"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certFile, keyFile := filepath.Join(dir, "client.crt"), filepath.Join(dir, "client.key")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0600); err != nil {
		t.Fatal(err)
	}
	return certFile, keyFile, controlapi.CertificateFingerprint(der)
}

func newCLIFixture(t *testing.T) cliFixture {
	t.Helper()
	return newCLIFixtureWithStatus(t, convergedStatus(time.Now()))
}

func newCLIFixtureWithStatus(t *testing.T, status deploymentstatus.Deployment) cliFixture {
	t.Helper()
	dir := t.TempDir()
	certFile, keyFile, fingerprint := writeClientCertificate(t, dir)
	dex := newOIDCFixture(t, "incus-ops", map[string]any{"groups": []string{"platform-admins"}})
	github := newOIDCFixture(t, "incus-ops-control", map[string]any{"repository": "example/deployment", "ref": "refs/heads/main"})
	spec := manifest.ControlAPISpec{
		OIDC: []manifest.ControlOIDCRule{
			{Name: "dex", Issuer: dex.server.URL, Audience: "incus-ops", Role: "admin", DeviceClientID: "incus-ops",
				Claims: map[string][]string{"groups": {"platform-admins"}}},
			{Name: "github", Issuer: github.server.URL, Audience: "incus-ops-control", Role: "readonly",
				Claims: map[string][]string{"repository": {"example/deployment"}, "ref": {"refs/heads/main"}}},
		},
		ClientCertificates: []manifest.ControlClientCertificate{{Name: "operator", Fingerprint: fingerprint, Role: "admin"}},
	}
	auth, err := controlapi.NewAuthenticator(spec, dex.server.Client())
	if err != nil {
		t.Fatal(err)
	}
	identity, pin, err := controlapi.LoadOrCreateIdentity(dir, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	hub := controlapi.NewHub(0)
	hub.Publish([]byte(`{"Kind":"source","Fresh":true}`))
	server := httptest.NewUnstartedServer(controlapi.NewHandler(
		controlapi.NewService(cliBackend{status: status}, hub, nil), auth, controlapi.DeviceLogins(spec), nil))
	server.TLS = controlapi.ServerTLSConfig(identity)
	server.EnableHTTP2 = true
	server.StartTLS()
	t.Cleanup(server.Close)
	conf := filepath.Join(dir, "conf")
	t.Setenv(confEnv, conf)
	t.Setenv(tokenEnv, "")
	previous := oidcHTTPClient
	oidcHTTPClient = dex.server.Client()
	t.Cleanup(func() { oidcHTTPClient = previous })
	return cliFixture{url: server.URL, pin: "sha256:" + pin, clientCert: certFile, clientKy: keyFile, dex: dex, github: github, conf: conf}
}

func runCLI(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code := run(args, &out, &errOut)
	return code, out.String(), errOut.String()
}

func TestConfigurationStopReadbackOverControlAPI(t *testing.T) {
	status := convergedStatus(time.Now())
	status.Resources = append(status.Resources,
		deploymentstatus.Resource{
			Kind: "Instance", Name: "blocked", Project: status.Project, Accepted: true,
			Diff:           deploymentstatus.Diff{State: "Blocked", Reason: "file_update_pending", Fields: []string{"devices"}},
			Reconciliation: deploymentstatus.Condition{State: deploymentstatus.Pending, Reason: "file_update_pending"},
		},
		deploymentstatus.Resource{
			Kind: "Instance", Name: "restartable", Project: status.Project, Accepted: true,
			Diff:           deploymentstatus.Diff{State: "Drifted", Reason: "authorized_configuration_stop", Fields: []string{"devices"}},
			Reconciliation: deploymentstatus.Condition{State: deploymentstatus.Pending, Reason: "action_pending"},
		},
	)
	f := newCLIFixtureWithStatus(t, status)
	remote := []string{"--control-url", f.url, "--server-pin", f.pin, "--client-cert", f.clientCert, "--client-key", f.clientKy}
	for _, format := range [][]string{nil, {"-o", "json"}, {"-o", "yaml"}} {
		for _, instance := range []struct{ name, state, reason string }{
			{"blocked", "Blocked", "file_update_pending"},
			{"restartable", "Drifted", "authorized_configuration_stop"},
		} {
			args := append([]string{"diff", "instance", instance.name}, remote...)
			code, out, stderr := runCLI(t, append(args, format...)...)
			if code != 1 || stderr != "" || !strings.Contains(out, instance.state) ||
				!strings.Contains(out, instance.reason) || !strings.Contains(out, "devices") {
				t.Fatalf("%s %v: exit=%d stdout=%q stderr=%q", instance.name, format, code, out, stderr)
			}
		}
	}
	args := append([]string{"status", "--expect-revision", status.ActiveRevision, "--expect-digest", status.Release.PinnedDigest, "-o", "json"}, remote...)
	if code, out, stderr := runCLI(t, args...); code != 1 || !strings.Contains(out, "resource_not_converged") {
		t.Fatalf("strict verification over mTLS: exit=%d stdout=%q stderr=%q", code, out, stderr)
	}
}

func TestRemoteStoreAndMTLSReadback(t *testing.T) {
	f := newCLIFixture(t)
	if code, _, stderr := runCLI(t, "status"); code != 2 || !strings.Contains(stderr, "remote add") {
		t.Fatalf("status without a remote: %d %s", code, stderr)
	}
	if code, out, stderr := runCLI(t, "remote", "add", "lab", f.url, "--auth-type", "tls", "--server-pin", f.pin,
		"--client-cert", f.clientCert, "--client-key", f.clientKy); code != 0 {
		t.Fatalf("remote add: %d %s %s", code, out, stderr)
	}
	info, err := os.Stat(filepath.Join(f.conf, "config.json"))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("remote store mode: %v %v", info, err)
	}
	code, out, _ := runCLI(t, "remote", "list", "-o", "json")
	if code != 0 || !strings.Contains(out, `"defaultRemote": "lab"`) {
		t.Fatalf("remote list: %d %s", code, out)
	}
	code, out, stderr := runCLI(t, "status", "-o", "json")
	if code != 0 || !strings.Contains(out, `"schemaVersion": 1`) || stderr != "" {
		t.Fatalf("status over mTLS: %d %s %s", code, out, stderr)
	}
	revision, digest := strings.Repeat("a", 40), "sha256:"+strings.Repeat("b", 64)
	code, out, _ = runCLI(t, "status", "--expect-revision", revision, "--expect-digest", digest, "-o", "json")
	if code != 0 || !strings.Contains(out, `"state": "Verified"`) {
		t.Fatalf("exact rollout over the API: %d %s", code, out)
	}
	code, out, _ = runCLI(t, "status", "--expect-revision", strings.Repeat("9", 40), "--expect-digest", digest, "-o", "json")
	if code != 1 || !strings.Contains(out, "revision_mismatch") {
		t.Fatalf("wrong revision must exit 1 with a reason: %d %s", code, out)
	}
	for _, args := range [][]string{
		{"get", "instances", "-o", "json"},
		{"describe", "instance", "broker", "-o", "json"},
		{"journal", "-o", "json"},
		{"sync", "-o", "json"},
	} {
		if code, out, stderr := runCLI(t, args...); code != 0 || out == "" {
			t.Fatalf("%v: %d %s %s", args, code, out, stderr)
		}
	}
	// The fixture's resources carry no diff evidence, so diff reports drift.
	if code, out, _ := runCLI(t, "diff", "-o", "json"); code != 1 || !strings.Contains(out, `"drifted"`) {
		t.Fatalf("diff over the API: %d %s", code, out)
	}
	code, out, _ = runCLI(t, "events", "--tail", "5")
	if code != 0 || !strings.Contains(out, `"Kind":"source"`) {
		t.Fatalf("events: %d %s", code, out)
	}
	if code, _, _ := runCLI(t, "remote", "add", "other", f.url, "--auth-type", "tls", "--server-pin", "sha256:"+strings.Repeat("0", 64),
		"--client-cert", f.clientCert, "--client-key", f.clientKy); code != 0 {
		t.Fatal("second remote")
	}
	if code, _, stderr := runCLI(t, "status", "--remote", "other"); code != 2 || !strings.Contains(stderr, "pinned key") {
		t.Fatalf("a remote with a wrong pin must fail: %d %s", code, stderr)
	}
	if code, _, _ := runCLI(t, "remote", "switch", "other"); code != 0 {
		t.Fatal("switch")
	}
	if code, _, _ := runCLI(t, "remote", "remove", "other"); code != 0 {
		t.Fatal("remove")
	}
	_, out, _ = runCLI(t, "remote", "list", "-o", "json")
	if strings.Contains(out, `"other"`) || strings.Contains(out, `"defaultRemote"`) {
		t.Fatalf("removed default remote survived: %s", out)
	}
}

func TestGitHubActionsIdentityReadsButCannotSync(t *testing.T) {
	f := newCLIFixture(t)
	var audience atomic.Value
	tokens := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "bearer runtime-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		audience.Store(r.URL.Query().Get("audience"))
		_ = json.NewEncoder(w).Encode(map[string]string{"value": f.github.mint(t, time.Minute)})
	}))
	defer tokens.Close()
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_URL", tokens.URL+"/token?api-version=2.0")
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN", "runtime-token")
	revision, digest := strings.Repeat("a", 40), "sha256:"+strings.Repeat("b", 64)
	base := []string{"--control-url", f.url, "--server-pin", f.pin, "--oidc-github-actions", "--oidc-audience", "incus-ops-control"}
	code, out, stderr := runCLI(t, append([]string{"status", "--expect-revision", revision, "--expect-digest", digest, "-o", "json"}, base...)...)
	if code != 0 || !strings.Contains(out, `"state": "Verified"`) {
		t.Fatalf("CI readback: %d %s %s", code, out, stderr)
	}
	if audience.Load() != "incus-ops-control" {
		t.Fatalf("token requested for audience %v", audience.Load())
	}
	code, _, stderr = runCLI(t, append([]string{"sync"}, base...)...)
	if code != 2 || !strings.Contains(stderr, "denied") {
		t.Fatalf("readonly CI identity triggered a sync: %d %s", code, stderr)
	}
	if code, _, _ := runCLI(t, "status", "--control-url", f.url, "--oidc-github-actions"); code != 2 {
		t.Fatal("GitHub Actions identity without an audience was accepted")
	}
}

func TestDeviceLoginAndRefresh(t *testing.T) {
	f := newCLIFixture(t)
	code, out, stderr := runCLI(t, "remote", "add", "lab", f.url, "--server-pin", f.pin)
	if code != 0 || !strings.Contains(stderr, "ABCD-EFGH") {
		t.Fatalf("device login: %d %s %s", code, out, stderr)
	}
	tokenFile := filepath.Join(f.conf, "oidctokens", "lab.json")
	if info, err := os.Stat(tokenFile); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("token cache: %v %v", info, err)
	}
	if code, _, stderr := runCLI(t, "sync"); code != 0 {
		t.Fatalf("admin device identity could not sync: %s", stderr)
	}
	// An expired ID token is refreshed with the cached refresh token.
	expired, _ := json.Marshal(cachedToken{AccessToken: "opaque", RefreshToken: "refresh", IDToken: f.dex.mint(t, -time.Minute)})
	if err := os.WriteFile(tokenFile, expired, 0600); err != nil {
		t.Fatal(err)
	}
	if code, _, stderr := runCLI(t, "status"); code != 0 || f.dex.refreshes.Load() != 1 {
		t.Fatalf("refresh: %d %s (refreshes %d)", code, stderr, f.dex.refreshes.Load())
	}
	// Without a refresh token the CLI asks for a new login.
	stale, _ := json.Marshal(cachedToken{AccessToken: "opaque", IDToken: f.dex.mint(t, -time.Minute)})
	if err := os.WriteFile(tokenFile, stale, 0600); err != nil {
		t.Fatal(err)
	}
	if code, _, stderr := runCLI(t, "status"); code != 2 || !strings.Contains(stderr, "remote login lab") {
		t.Fatalf("expired login: %d %s", code, stderr)
	}
}

func TestLegacyReadbackIsDeprecatedAndExclusive(t *testing.T) {
	f := newCLIFixture(t)
	file := filepath.Join(t.TempDir(), "status.json")
	raw, _ := json.Marshal(convergedStatus(time.Now()))
	if err := os.WriteFile(file, raw, 0600); err != nil {
		t.Fatal(err)
	}
	code, _, stderr := runCLI(t, "status", "--status-file", file)
	if code != 0 || !strings.HasPrefix(stderr, "Deprecated:") {
		t.Fatalf("legacy notice: %d %q", code, stderr)
	}
	if code, _, _ := runCLI(t, "status", "--status-file", file, "--control-url", f.url); code != 2 {
		t.Fatal("legacy and control API readback combined")
	}
}
