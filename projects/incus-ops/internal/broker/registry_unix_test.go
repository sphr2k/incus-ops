//go:build linux || darwin

package broker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sphr2k/incus-ops/internal/policy"
)

func TestRegistrySocketScopeAndOnlineRotation(t *testing.T) {
	cfg, publisher := brokerFixture(t)
	cfg.RegistrySocketDir = filepath.Join(filepath.Dir(cfg.SocketDir), "r")
	if err := os.Mkdir(cfg.RegistrySocketDir, 0700); err != nil {
		t.Fatal(err)
	}
	cfg.RegistryAllowlist = filepath.Join(t.TempDir(), "allow.json")
	cfg.CredentialsDir = t.TempDir()
	dir := filepath.Join(cfg.CredentialsDir, "ops-test", "private")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "token"), []byte("dp.st."+strings.Repeat("a", 40)), 0400); err != nil {
		t.Fatal(err)
	}
	source := policy.ProviderSource{Doppler: &policy.DopplerSource{
		Project: "fixture", Config: "test", TokenKey: "token", MaxAge: time.Hour,
		Token: policy.LocalSource{Volume: "ops-test", Directory: "private", UID: uint32(os.Getuid()), GID: uint32(os.Getgid())},
	}}
	grant := policy.RegistryGrant{Target: policy.RegistryTarget{Project: "test", Image: "app", Secret: "pull",
		Registry: "https://registry.example", Repository: "team/app", Digest: "sha256:" + strings.Repeat("f", 64)},
		Username: policy.Projection{Source: source, Key: "REGISTRY_USER"},
		Password: policy.Projection{Source: source, Key: "REGISTRY_PASSWORD"}}
	rules := []registryRule{{grant.Target.Project, grant.Target.Registry, grant.Target.Repository,
		grant.Username.Selector(), grant.Password.Selector()}}
	raw, err := json.Marshal(rules)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.RegistryAllowlist, raw, 0600); err != nil {
		t.Fatal(err)
	}

	s := openBroker(t, cfg, nil)
	t.Cleanup(s.close)
	unapproved := grant
	unapproved.Target.Image = "unapproved"
	unapproved.Target.Repository = "team/unapproved"
	revision, err := policy.Publish(publisher, policy.Bundle{Version: policy.Version, Epoch: cfg.Epoch, Generation: 1,
		Bindings: []policy.Binding{}, Registries: []policy.RegistryGrant{grant, unapproved}})
	if err != nil {
		t.Fatal(err)
	}
	checkReload(t, s)
	var calls atomic.Int32
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		n := calls.Add(1)
		query := req.URL.Query()
		if query.Get("project") != "fixture" || query.Get("config") != "test" ||
			query.Get("secrets") != "REGISTRY_PASSWORD,REGISTRY_USER" {
			t.Error("Doppler request did not select the two authorized provider keys")
		}
		_, _ = fmt.Fprintf(w, `{"REGISTRY_USER":"fixture","REGISTRY_PASSWORD":"synthetic-%d","UNRELATED":"ignored"}`, n)
	}))
	defer upstream.Close()
	s.resolver.dopplerTransport = registryRoundTrip(func(req *http.Request) (*http.Response, error) {
		cloned := req.Clone(req.Context())
		cloned.URL.Host = strings.TrimPrefix(upstream.URL, "https://")
		return upstream.Client().Transport.RoundTrip(cloned)
	})
	stop, err := s.startRegistryListener(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()

	socket := filepath.Join(cfg.RegistrySocketDir, policy.RegistrySocket)
	client := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}}
	request := func(target policy.RegistryTarget, status int, password string) {
		t.Helper()
		raw, err := json.Marshal(policy.RegistryRequest{Revision: revision, Target: target})
		if err != nil {
			t.Fatal(err)
		}
		res, err := client.Post("http://broker"+policy.RegistryPath, "application/json", bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		if res.StatusCode != status {
			t.Fatalf("status = %d, want %d", res.StatusCode, status)
		}
		if status == http.StatusOK {
			var auth policy.RegistryCredentials
			if err := json.NewDecoder(res.Body).Decode(&auth); err != nil || auth.Username != "fixture" || auth.Password != password {
				t.Fatal("management socket did not deliver the expected rotated projection")
			}
		}
	}
	other := grant.Target
	other.Registry = "https://other.example"
	request(other, http.StatusForbidden, "")
	other = grant.Target
	other.Repository = "team/other"
	request(other, http.StatusForbidden, "")
	request(unapproved.Target, http.StatusForbidden, "")
	if calls.Load() != 0 {
		t.Fatal("denied requests reached Doppler")
	}
	requestOnly := policy.RegistryRequest{Revision: revision, Target: grant.Target}
	if err := policy.CheckRegistryAuthorization(t.Context(), cfg.RegistrySocketDir, requestOnly); err != nil || calls.Load() != 0 {
		t.Fatal("reuse authorization could not be verified without a provider request")
	}
	request(grant.Target, http.StatusOK, "synthetic-1")
	got, err := policy.ResolveRegistryCredentials(t.Context(), cfg.RegistrySocketDir, policy.RegistryRequest{Revision: revision, Target: grant.Target})
	if err != nil || got.Username != "fixture" || got.Password != "synthetic-2" {
		t.Fatal("management client did not receive the rotated projection")
	}
	if calls.Load() != 2 {
		t.Fatal("required pulls reused a cached credential")
	}
	if _, err := policy.Publish(publisher, policy.Bundle{Version: policy.Version, Epoch: cfg.Epoch, Generation: 2,
		Bindings: []policy.Binding{}}); err != nil {
		t.Fatal(err)
	}
	request(grant.Target, http.StatusForbidden, "")
	if calls.Load() != 2 {
		t.Fatal("revoked grant reached Doppler")
	}
}

type registryRoundTrip func(*http.Request) (*http.Response, error)

func (f registryRoundTrip) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}
