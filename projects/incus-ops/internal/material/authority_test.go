package material

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/certs"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
)

func writeCredFile(t *testing.T, root, vol, dir, key, content string) {
	t.Helper()
	full := filepath.Join(root, vol, strings.TrimPrefix(dir, "/"))
	if err := os.MkdirAll(full, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(full, key), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func makeSelfSignedCert(t *testing.T, dnsName string, notAfter time.Time) (chainPEM, keyPEM []byte) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: dnsName},
		DNSNames:     []string{dnsName},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
}

func TestAuthorityDeduplicatedRefreshNoOpGenerationAndRotation(t *testing.T) {
	credDir := t.TempDir()
	const dopplerToken = "dp.st.synthetic.reconciler.only.token"
	writeCredFile(t, credDir, "ops-creds", "doppler", "service-token", dopplerToken)

	var mu sync.Mutex
	currentVal := "secret-v1"
	var dopplerErr error
	var calls atomic.Int32

	now := time.Now().UTC().Truncate(time.Millisecond)
	var clockMu sync.Mutex
	clock := now

	auth, err := NewAuthority(Config{
		CredentialsDir: credDir,
		Now: func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return clock
		},
		Doppler: DopplerReaderFunc(func(_ context.Context, project, config, token string, _ []string) (map[string]string, error) {
			calls.Add(1)
			if project != "homelab" || config != "prod" || token != dopplerToken {
				return nil, ErrSourceDenied
			}
			mu.Lock()
			defer mu.Unlock()
			if dopplerErr != nil {
				return nil, dopplerErr
			}
			// Provider returns extra unselected secrets too; brokers must never receive them.
			return map[string]string{
				"APP_KEY":       currentVal,
				"OTHER_SECRET":  "must-not-be-delivered",
				"DOPPLER_TOKEN": dopplerToken,
			}, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}

	dopplerSrc := policy.ProviderSource{
		Doppler: &policy.DopplerSource{
			Project:  "homelab",
			Config:   "prod",
			Token:    policy.LocalSource{Volume: "ops-creds", Directory: "doppler"},
			TokenKey: "service-token",
			MaxAge:   5 * time.Minute,
		},
	}
	rev := policy.Revision{Epoch: uuid.New(), Generation: 1, Hash: strings.Repeat("a", 64)}
	sessionA, sessionB := uuid.New(), uuid.New()

	bindingA := policy.Binding{
		ID:         "b-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		ResourceID: uuid.New(),
		Env:        map[string]string{"APP_KEY": "APP_KEY"},
		Outputs:    map[string]policy.Projection{"APP_KEY": {Source: dopplerSrc, Key: "APP_KEY"}},
	}
	bindingB := policy.Binding{
		ID:         "b-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		ResourceID: uuid.New(),
		Env:        map[string]string{"APP_KEY": "APP_KEY"},
		Outputs:    map[string]policy.Projection{"APP_KEY": {Source: dopplerSrc, Key: "APP_KEY"}},
	}

	// Both members resolve from the same Doppler provider -> deduplicated into 1 source read.
	resA, err := auth.ResolveBinding(t.Context(), ProtectedIndex{}, rev, sessionA, bindingA, time.Time{})
	if err != nil || !resA.Changed {
		t.Fatalf("bindingA initial resolve failed: res=%+v err=%v", resA, err)
	}
	resB, err := auth.ResolveBinding(t.Context(), ProtectedIndex{}, rev, sessionB, bindingB, time.Time{})
	if err != nil || !resB.Changed {
		t.Fatalf("bindingB initial resolve failed: res=%+v err=%v", resB, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 deduplicated Doppler read across two members, got %d", calls.Load())
	}
	// Verify broker receives ONLY the declared projection.
	if len(resA.Bundle.Env) != 1 || resA.Bundle.Env["APP_KEY"] != "secret-v1" {
		t.Fatalf("unexpected env projection: %+v", resA.Bundle.Env)
	}
	if strings.Contains(resA.Bundle.MaterialGeneration, "secret-v1") {
		t.Fatal("opaque generation leaked secret value")
	}

	// Repeat within existing freshness -> exact same generation/revision, Changed=false.
	resAWithin, err := auth.ResolveBinding(t.Context(), ProtectedIndex{}, rev, sessionA, bindingA, time.Time{})
	if err != nil || resAWithin.Changed || resAWithin.Bundle.MaterialGeneration != resA.Bundle.MaterialGeneration || resAWithin.Bundle.MaterialRevision != resA.Bundle.MaterialRevision {
		t.Fatalf("in-window cache hit altered generation/revision: before=%+v after=%+v err=%v", resA.Bundle, resAWithin.Bundle, err)
	}

	// Advance past maxAge -> fresh read returns unchanged value -> Changed stays false (no app restart),
	// while delivery freshness and revision/generation advance so the broker accepts the renewed deadline.
	clockMu.Lock()
	clock = now.Add(6 * time.Minute)
	clockMu.Unlock()
	resA2, err := auth.ResolveBinding(t.Context(), ProtectedIndex{}, rev, sessionA, bindingA, clock)
	if err != nil {
		t.Fatalf("no-op refresh failed: %v", err)
	}
	if resA2.Changed || !resA2.Bundle.FreshUntil.After(clock) || resA2.Bundle.MaterialRevision != 2 || resA2.Bundle.MaterialGeneration == resA.Bundle.MaterialGeneration {
		t.Fatalf("no-op refresh did not renew delivery freshness cleanly: before=%+v after=%+v", resA.Bundle, resA2.Bundle)
	}

	// Rotate value -> Changed=true, new opaque generation and incremented MaterialRevision.
	mu.Lock()
	currentVal = "secret-v2"
	mu.Unlock()
	clockMu.Lock()
	clock = now.Add(12 * time.Minute)
	clockMu.Unlock()
	resA3, err := auth.ResolveBinding(t.Context(), ProtectedIndex{}, rev, sessionA, bindingA, clock)
	if err != nil || !resA3.Changed {
		t.Fatalf("rotation resolve failed: res=%+v err=%v", resA3, err)
	}
	if resA3.Bundle.MaterialGeneration == resA2.Bundle.MaterialGeneration || resA3.Bundle.MaterialRevision != 3 || resA3.Bundle.Env["APP_KEY"] != "secret-v2" {
		t.Fatalf("rotation did not advance generation/value: %+v", resA3.Bundle)
	}

	// Transient outage within freshness keeps last usable generation; explicit denial fences immediately.
	mu.Lock()
	dopplerErr = ErrSourceUnavailable
	mu.Unlock()
	resTransient, err := auth.ResolveBinding(t.Context(), ProtectedIndex{}, rev, sessionA, bindingA, clock.Add(time.Minute))
	if err != nil || resTransient.Changed || resTransient.Bundle.MaterialGeneration != resA3.Bundle.MaterialGeneration {
		t.Fatalf("transient outage did not preserve usable generation within freshness: res=%+v err=%v", resTransient, err)
	}
	mu.Lock()
	dopplerErr = ErrSourceDenied
	mu.Unlock()
	if _, err := auth.ResolveBinding(t.Context(), ProtectedIndex{}, rev, sessionA, bindingA, clock.Add(time.Minute)); !errors.Is(err, ErrSourceDenied) {
		t.Fatalf("explicit denial did not fence grant: %v", err)
	}
}

func TestAuthorityProtectedKeyRejectionIncludingAliasesAndPurposeBounds(t *testing.T) {
	credDir := t.TempDir()
	writeCredFile(t, credDir, "ops-management", "private", "incus-key", "synthetic-incus-key")
	writeCredFile(t, credDir, "ops-management", "private", "unreferenced", "synthetic-other-management-file")
	writeCredFile(t, credDir, "ops-management", "elsewhere", "file", "synthetic-other-directory")
	writeCredFile(t, credDir, "ops-tokens", "tokens", "cf-token", "synthetic-cf-token")
	writeCredFile(t, credDir, "ops-tokens", "tokens", "doppler-token", "synthetic-doppler-token")
	writeCredFile(t, credDir, "ops-tokens", "tokens", "reg-user", "synthetic-reg-user")
	writeCredFile(t, credDir, "ops-tokens", "tokens", "reg-pass", "synthetic-reg-pass")
	writeCredFile(t, credDir, "ops-tokens", "tokens", "app-public", "synthetic-app-secret")

	local := func(name, volume, directory string) manifest.SecretProvider {
		return manifest.SecretProvider{Metadata: manifest.Metadata{Name: name},
			Spec: manifest.SecretProviderSpec{Type: "localFile", LocalFile: &manifest.LocalFileSpec{Volume: volume, Directory: directory}}}
	}
	doppler := func(name string) manifest.SecretProvider {
		return manifest.SecretProvider{Metadata: manifest.Metadata{Name: name}, Spec: manifest.SecretProviderSpec{Type: "doppler",
			Doppler: &manifest.DopplerSpec{Project: "lab", Config: "prod", TokenRef: manifest.DirectSecretRef{Provider: "tokens-local", Key: "doppler-token"}}}}
	}
	// The same declaration admission validates: management credentials on
	// their own volume, tokens on another, and two aliases of one Doppler
	// config.
	set := manifest.Set{
		IncusOps: &manifest.IncusOps{Spec: manifest.IncusOpsSpec{
			BrokerProviders: []string{"workload-doppler"},
			Credentials: manifest.ManagementCredentials{
				IncusClientCertificate: manifest.DirectSecretRef{Provider: "management-local", Key: "incus-cert"},
				IncusClientKey:         manifest.DirectSecretRef{Provider: "management-local", Key: "incus-key"},
			},
		}},
		Providers: []manifest.SecretProvider{
			local("management-local", "ops-management", "private"), local("tokens-local", "ops-tokens", "tokens"),
			doppler("workload-doppler"),
		},
		DNSProviders: []manifest.DNSProvider{{
			Metadata: manifest.Metadata{Name: "cloudflare"},
			Spec: manifest.DNSProviderSpec{Type: "cloudflare", AllowedDomains: []string{"*.apps.example.test"},
				Cloudflare: &manifest.CloudflareDNSSpec{ZoneID: strings.Repeat("a", 32), Zone: "example.test",
					TokenRef: manifest.DirectSecretRef{Provider: "tokens-local", Key: "cf-token"}}},
		}},
		Instances: []manifest.Instance{{
			Metadata: manifest.Metadata{Name: "private-app"},
			Spec: manifest.InstanceSpec{Source: &manifest.ImageSourceSpec{OCI: &manifest.OCIImageSource{
				Registry: "ghcr.io", Repository: "example/private-app",
				PullAuth: &manifest.RegistryPullAuth{
					Username: manifest.DirectSecretRef{Provider: "tokens-local", Key: "reg-user"},
					Password: manifest.DirectSecretRef{Provider: "tokens-local", Key: "reg-pass"},
				},
			}}},
		}},
	}

	protected := BuildProtectedIndex(set)
	auth, err := NewAuthority(Config{CredentialsDir: credDir})
	if err != nil {
		t.Fatal(err)
	}
	rev := policy.Revision{Epoch: uuid.New(), Generation: 1, Hash: strings.Repeat("c", 64)}
	session := uuid.New()
	resolve := func(source policy.ProviderSource, key string) error {
		b := policy.Binding{ID: "b-cccccccccccccccccccccccccccccccc", ResourceID: uuid.New(),
			Env: map[string]string{"VALUE": "VALUE"}, Outputs: map[string]policy.Projection{"VALUE": {Source: source, Key: key}}}
		_, err := auth.ResolveBinding(t.Context(), protected, rev, session, b, time.Time{})
		return err
	}

	// A source is identified by what it reads, so another alias of the same
	// directory is the same source.
	tokens := policy.ProviderSource{LocalFile: &policy.LocalSource{Volume: "ops-tokens", Directory: "tokens"}}
	for _, key := range []string{"cf-token", "doppler-token", "reg-user", "reg-pass"} {
		if err := resolve(tokens, key); !errors.Is(err, ErrProtectedSource) {
			t.Fatalf("purpose-bound key %q was not rejected: %v", key, err)
		}
	}
	// Nothing on a management credential volume is available to a workload:
	// not the referenced keys, not another file, not another directory.
	for _, source := range []policy.LocalSource{{Volume: "ops-management", Directory: "private"}, {Volume: "ops-management", Directory: "elsewhere"}} {
		for _, key := range []string{"incus-key", "unreferenced", "file"} {
			if err := resolve(policy.ProviderSource{LocalFile: &source}, key); !errors.Is(err, ErrProtectedSource) {
				t.Fatalf("management volume file %s/%s was not rejected: %v", source.Directory, key, err)
			}
		}
	}
	// A key that no purpose claims on a non-management volume stays available.
	if err := resolve(tokens, "app-public"); err != nil {
		t.Fatalf("unprotected workload key failed: %v", err)
	}

	// Purpose-bound DNS credential resolution enforces zone and allowedDomains.
	tok, err := auth.ResolveDNS(t.Context(), set, "cloudflare", "example.test", []string{"api.apps.example.test"})
	if err != nil || tok != "synthetic-cf-token" {
		t.Fatalf("valid ResolveDNS failed: tok=%q err=%v", tok, err)
	}
	if _, err := auth.ResolveDNS(t.Context(), set, "cloudflare", "other.test", []string{"api.apps.example.test"}); !errors.Is(err, ErrPurposeDenied) {
		t.Fatalf("ResolveDNS accepted wrong zone: %v", err)
	}
	if _, err := auth.ResolveDNS(t.Context(), set, "cloudflare", "example.test", []string{"evil.other.test"}); !errors.Is(err, ErrPurposeDenied) {
		t.Fatalf("ResolveDNS accepted disallowed domain: %v", err)
	}

	// Purpose-bound registry credential resolution enforces canonical origin and repository.
	reg, err := auth.ResolveRegistry(t.Context(), set, "ghcr.io", "example/private-app")
	if err != nil || reg.Username != "synthetic-reg-user" || reg.Password != "synthetic-reg-pass" {
		t.Fatalf("valid ResolveRegistry failed: reg=%+v err=%v", reg, err)
	}
	if _, err := auth.ResolveRegistry(t.Context(), set, "ghcr.io", "example/other-repo"); !errors.Is(err, ErrPurposeDenied) {
		t.Fatalf("ResolveRegistry accepted unauthorized repository: %v", err)
	}
}

func TestAuthorityCoherentCertMagicProjectionWithoutExportDir(t *testing.T) {
	storageDir := t.TempDir()
	// ADR-032 target mode: ExportDir is empty (no shared export volume).
	mgr, err := certs.NewManager(certs.Config{StorageDir: storageDir})
	if err != nil {
		t.Fatal(err)
	}

	// Seed private ACME account key and issued cert/key in reconcile's private StorageDir.
	acmeAccountDir := filepath.Join(storageDir, "acme", "example-ca", "users", "default")
	if err := os.MkdirAll(acmeAccountDir, 0o700); err != nil {
		t.Fatal(err)
	}
	const acmePrivateKey = "PRIVATE-ACME-ACCOUNT-KEY-MUST-NEVER-LEAVE-RECONCILE"
	if err := os.WriteFile(filepath.Join(acmeAccountDir, "account.key"), []byte(acmePrivateKey), 0o600); err != nil {
		t.Fatal(err)
	}

	notAfter := time.Now().UTC().Add(48 * time.Hour).Truncate(time.Second)
	chain1, key1 := makeSelfSignedCert(t, "*.apps.example.test", notAfter)
	certDir := filepath.Join(storageDir, "incus-ops-certs", "edge-wildcard")
	if err := os.MkdirAll(certDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(certDir, "chain.pem"), chain1, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(certDir, "key.pem"), key1, 0o600); err != nil {
		t.Fatal(err)
	}

	auth, err := NewAuthority(Config{Certs: mgr})
	if err != nil {
		t.Fatal(err)
	}
	rev := policy.Revision{Epoch: uuid.New(), Generation: 1, Hash: strings.Repeat("e", 64)}
	session := uuid.New()
	binding := policy.Binding{
		ID:         "b-eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee",
		ResourceID: uuid.New(),
		Files: map[string]string{
			"/run/secrets/tls.crt": "TLS_CHAIN",
			"/run/secrets/tls.key": "TLS_KEY",
		},
		Outputs: map[string]policy.Projection{
			"TLS_CHAIN": {Certificate: &policy.CertificateSource{Name: "edge-wildcard", Part: policy.CertificateChain}},
			"TLS_KEY":   {Certificate: &policy.CertificateSource{Name: "edge-wildcard", Part: policy.CertificatePrivateKey}},
		},
	}

	res, err := auth.ResolveBinding(t.Context(), ProtectedIndex{}, rev, session, binding, time.Time{})
	if err != nil || !res.Changed {
		t.Fatalf("cert projection resolve failed: res=%+v err=%v", res, err)
	}
	if res.Bundle.Files["/run/secrets/tls.crt"] != string(chain1) || res.Bundle.Files["/run/secrets/tls.key"] != string(key1) {
		t.Fatal("coherent TLS pair mismatch")
	}
	for _, v := range res.Bundle.Files {
		if strings.Contains(v, acmePrivateKey) {
			t.Fatal("ACME account key leaked into workload projection")
		}
	}

	// Revoke removes cert projection while keeping ACME account key private in StorageDir.
	if err := mgr.Revoke("edge-wildcard"); err != nil {
		t.Fatal(err)
	}
	if _, err := auth.ResolveBinding(t.Context(), ProtectedIndex{}, rev, session, binding, time.Time{}); !errors.Is(err, ErrCertificateUnready) {
		t.Fatalf("revoked certificate was still projected: %v", err)
	}
	if _, err := os.Stat(filepath.Join(acmeAccountDir, "account.key")); err != nil {
		t.Fatalf("Revoke unexpectedly deleted private ACME account key: %v", err)
	}
}

func TestAuthorityPerCallerMaxAgeAndPerKeyDeadlines(t *testing.T) {
	credDir := t.TempDir()
	writeCredFile(t, credDir, "ops-creds", "doppler", "tok", "dp.st.synthetic")

	now := time.Now().UTC().Truncate(time.Millisecond)
	clock := now
	var calls atomic.Int32
	auth, err := NewAuthority(Config{
		CredentialsDir: credDir,
		Now:            func() time.Time { return clock },
		Doppler: DopplerReaderFunc(func(_ context.Context, _, _, _ string, keys []string) (map[string]string, error) {
			calls.Add(1)
			out := make(map[string]string, len(keys))
			for _, k := range keys {
				out[k] = "val-" + k
			}
			return out, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	rev := policy.Revision{Epoch: uuid.New(), Generation: 1, Hash: strings.Repeat("d", 64)}
	session := uuid.New()
	longSrc := policy.ProviderSource{Doppler: &policy.DopplerSource{
		Project: "lab", Config: "prod", Token: policy.LocalSource{Volume: "ops-creds", Directory: "doppler"}, TokenKey: "tok", MaxAge: time.Hour,
	}}
	shortSrc := policy.ProviderSource{Doppler: &policy.DopplerSource{
		Project: "lab", Config: "prod", Token: policy.LocalSource{Volume: "ops-creds", Directory: "doppler"}, TokenKey: "tok", MaxAge: time.Minute,
	}}

	// Minute 0: fetch KEY_A under 1h maxAge.
	bA := policy.Binding{ID: "b-11111111111111111111111111111111", ResourceID: uuid.New(), Env: map[string]string{"A": "A"}, Outputs: map[string]policy.Projection{"A": {Source: longSrc, Key: "KEY_A"}}}
	if _, err := auth.ResolveBinding(t.Context(), ProtectedIndex{}, rev, session, bA, time.Time{}); err != nil {
		t.Fatal(err)
	}

	// Minute 2: shortSrc (1m maxAge) MUST NOT reuse the 2-minute-old KEY_A snapshot.
	clock = now.Add(2 * time.Minute)
	bShort := policy.Binding{ID: "b-22222222222222222222222222222222", ResourceID: uuid.New(), Env: map[string]string{"A": "A"}, Outputs: map[string]policy.Projection{"A": {Source: shortSrc, Key: "KEY_A"}}}
	resShort, err := auth.ResolveBinding(t.Context(), ProtectedIndex{}, rev, session, bShort, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 || !resShort.Bundle.FreshUntil.Equal(clock.Add(time.Minute)) {
		t.Fatalf("short maxAge caller reused stale snapshot or wrong deadline: calls=%d freshUntil=%v", calls.Load(), resShort.Bundle.FreshUntil)
	}

	// Minute 3: fetch KEY_B under 5m maxAge; fetching KEY_B must NOT extend KEY_A's original fetchedAt (minute 2).
	fiveMinSrc := policy.ProviderSource{Doppler: &policy.DopplerSource{
		Project: "lab", Config: "prod", Token: policy.LocalSource{Volume: "ops-creds", Directory: "doppler"}, TokenKey: "tok", MaxAge: 5 * time.Minute,
	}}
	clock = now.Add(3 * time.Minute)
	bB := policy.Binding{ID: "b-33333333333333333333333333333333", ResourceID: uuid.New(), Env: map[string]string{"B": "B"}, Outputs: map[string]policy.Projection{"B": {Source: fiveMinSrc, Key: "KEY_B"}}}
	if _, err := auth.ResolveBinding(t.Context(), ProtectedIndex{}, rev, session, bB, time.Time{}); err != nil {
		t.Fatal(err)
	}
	// Minute 7: KEY_A was last fetched at minute 2 (expires at minute 7 under 5m maxAge), so it MUST be refetched.
	clock = now.Add(7 * time.Minute)
	bA5 := policy.Binding{ID: "b-44444444444444444444444444444444", ResourceID: uuid.New(), Env: map[string]string{"A": "A"}, Outputs: map[string]policy.Projection{"A": {Source: fiveMinSrc, Key: "KEY_A"}}}
	beforeCalls := calls.Load()
	if _, err := auth.ResolveBinding(t.Context(), ProtectedIndex{}, rev, session, bA5, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != beforeCalls+1 {
		t.Fatal("fetching KEY_B improperly extended KEY_A's cached deadline")
	}
}
