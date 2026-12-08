package certs

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/libdns/libdns"
)

func TestNewManagerEnforcesStrictStorageExportSeparation(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range [][2]string{
		{dir, dir},
		{string(filepath.Separator), dir},
		{dir, filepath.Join(dir, "export")},
		{filepath.Join(dir, "storage"), dir},
		{"relative/storage", filepath.Join(dir, "export")},
	} {
		if _, err := NewManager(Config{StorageDir: tc[0], ExportDir: tc[1]}); err == nil {
			t.Fatalf("expected error for overlapping/relative dirs %v", tc)
		}
	}
	storage := filepath.Join(dir, "state")
	export := filepath.Join(dir, "state-export")
	if _, err := NewManager(Config{StorageDir: storage, ExportDir: export}); err != nil {
		t.Fatalf("expected sibling directories with a shared name prefix to be accepted: %v", err)
	}
}

func TestCloudflareDNS01ProviderScopeEnforcement(t *testing.T) {
	p := &CloudflareDNS01Provider{
		ZoneID:         strings.Repeat("a", 32),
		Zone:           "example.test",
		AllowedDomains: []string{"apps.example.test"},
	}
	// Allowed: _acme-challenge.apps.example.test TXT
	fqdn, val, err := p.validateRecord("example.test.", libdns.TXT{Name: "_acme-challenge.apps", Text: "token123"})
	if err != nil || fqdn != "_acme-challenge.apps.example.test" || val != "token123" {
		t.Fatalf("expected valid challenge record, got fqdn=%q val=%q err=%v", fqdn, val, err)
	}
	// Denied: non-TXT, non-_acme-challenge (external-dns TXT), wrong zone, out-of-scope domain.
	for name, rec := range map[string]struct {
		zone string
		rec  libdns.Record
	}{
		"non-TXT":       {"example.test.", libdns.Address{Name: "_acme-challenge.apps"}},
		"external-dns":  {"example.test.", libdns.TXT{Name: "ops-txt.apps", Text: "heritage=external-dns"}},
		"wrong zone":    {"other.test.", libdns.TXT{Name: "_acme-challenge.apps", Text: "tok"}},
		"out of domain": {"example.test.", libdns.TXT{Name: "_acme-challenge.admin", Text: "tok"}},
	} {
		if _, _, err := p.validateRecord(rec.zone, rec.rec); err == nil {
			t.Fatalf("expected scope rejection for %s", name)
		}
	}
}

func TestExporterValidatesMatchingKeypairAndRevokes(t *testing.T) {
	exp, err := NewExporter(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	certA, keyA := selfSignedPair(t, []string{"*.apps.example.test"})
	_, keyB := selfSignedPair(t, []string{"*.apps.example.test"})

	// Mismatched keypair must be rejected.
	if _, _, _, err := exp.Export("edge", certA, keyB); err == nil {
		t.Fatal("exporter accepted mismatched chain and private key")
	}

	gen1, notAfter, changed, err := exp.Export("edge", certA, keyA)
	if err != nil || !changed || gen1 == "" || notAfter.IsZero() {
		t.Fatalf("first export failed: gen=%q changed=%t err=%v", gen1, changed, err)
	}
	// Second export with identical bytes is a no-op.
	gen2, _, changed2, err := exp.Export("edge", certA, keyA)
	if err != nil || changed2 || gen2 != gen1 {
		t.Fatalf("idempotent export failed: gen=%q changed=%t err=%v", gen2, changed2, err)
	}
	// Metadata readback matches SANs and generation.
	metaGen, _, sans, err := exp.ReadMetadata("edge")
	if err != nil || metaGen != gen1 || !slices.Equal(sans, []string{"*.apps.example.test"}) {
		t.Fatalf("metadata mismatch: gen=%q sans=%v err=%v", metaGen, sans, err)
	}
	// Revoke removes exported material.
	if err := exp.Revoke("edge"); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := exp.ReadMetadata("edge"); err != ErrNotExported {
		t.Fatalf("expected ErrNotExported after revoke, got %v", err)
	}
}

func selfSignedPair(t *testing.T, sans []string) ([]byte, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: sans[0]},
		DNSNames:     sans,
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	return certPEM, keyPEM
}

// memoryDNS01 records DNS-01 TXT creations and deletions for ACME fixture tests.
type memoryDNS01 struct {
	mu       sync.Mutex
	appended []string
	deleted  []string
}

func (m *memoryDNS01) AppendRecords(_ context.Context, zone string, recs []libdns.Record) ([]libdns.Record, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range recs {
		m.appended = append(m.appended, r.RR().Name+"."+strings.TrimSuffix(zone, "."))
	}
	return recs, nil
}

func (m *memoryDNS01) DeleteRecords(_ context.Context, zone string, recs []libdns.Record) ([]libdns.Record, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range recs {
		m.deleted = append(m.deleted, r.RR().Name+"."+strings.TrimSuffix(zone, "."))
	}
	return recs, nil
}

// startACMEFixture runs a minimal RFC 8555 ACME TLS server supporting DNS-01
// issuance and renewal for exact wildcard SANs.
func startACMEFixture(t *testing.T) (*httptest.Server, *x509.CertPool, *atomic.Int32) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(100),
		Subject:               pkix.Name{CommonName: "Fixture ACME Root CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(48 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}

	var issuedCount atomic.Int32
	var mu sync.Mutex
	var lastOrderCert []byte
	var lastOrderDomains []string
	var serverURL string

	jwsPayload := func(r *http.Request) []byte {
		body, _ := io.ReadAll(r.Body)
		var env struct {
			Payload string `json:"payload"`
		}
		_ = json.Unmarshal(body, &env)
		raw, _ := base64.RawURLEncoding.DecodeString(env.Payload)
		return raw
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/dir", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"newNonce":   serverURL + "/nonce",
			"newAccount": serverURL + "/acct",
			"newOrder":   serverURL + "/order",
		})
	})
	mux.HandleFunc("/nonce", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Replay-Nonce", fmt.Sprintf("nonce-%d", time.Now().UnixNano()))
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/acct", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Replay-Nonce", fmt.Sprintf("nonce-%d", time.Now().UnixNano()))
		w.Header().Set("Location", serverURL+"/acct/1")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "valid"})
	})
	mux.HandleFunc("/order", func(w http.ResponseWriter, r *http.Request) {
		raw := jwsPayload(r)
		var req struct {
			Identifiers []struct {
				Type  string `json:"type"`
				Value string `json:"value"`
			} `json:"identifiers"`
		}
		_ = json.Unmarshal(raw, &req)
		mu.Lock()
		lastOrderDomains = nil
		for _, id := range req.Identifiers {
			lastOrderDomains = append(lastOrderDomains, id.Value)
		}
		mu.Unlock()

		w.Header().Set("Replay-Nonce", fmt.Sprintf("nonce-%d", time.Now().UnixNano()))
		w.Header().Set("Location", serverURL+"/order/1")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":         "pending",
			"identifiers":    req.Identifiers,
			"authorizations": []string{serverURL + "/authz/1"},
			"finalize":       serverURL + "/order/1/finalize",
		})
	})
	mux.HandleFunc("/authz/1", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		domain := "apps.example.test"
		wildcard := false
		if len(lastOrderDomains) > 0 {
			if strings.HasPrefix(lastOrderDomains[0], "*.") {
				wildcard = true
				domain = strings.TrimPrefix(lastOrderDomains[0], "*.")
			} else {
				domain = lastOrderDomains[0]
			}
		}
		mu.Unlock()
		w.Header().Set("Replay-Nonce", fmt.Sprintf("nonce-%d", time.Now().UnixNano()))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":     "valid",
			"identifier": map[string]string{"type": "dns", "value": domain},
			"wildcard":   wildcard,
			"challenges": []map[string]any{
				{
					"type":   "dns-01",
					"status": "valid",
					"url":    serverURL + "/chal/1",
					"token":  "fixture-dns01-token",
				},
			},
		})
	})
	mux.HandleFunc("/chal/1", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Replay-Nonce", fmt.Sprintf("nonce-%d", time.Now().UnixNano()))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"type":   "dns-01",
			"status": "valid",
			"url":    serverURL + "/chal/1",
			"token":  "fixture-dns01-token",
		})
	})
	mux.HandleFunc("/order/1", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Replay-Nonce", fmt.Sprintf("nonce-%d", time.Now().UnixNano()))
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		hasCert := len(lastOrderCert) > 0
		domains := slices.Clone(lastOrderDomains)
		mu.Unlock()
		var ids []map[string]string
		for _, d := range domains {
			ids = append(ids, map[string]string{"type": "dns", "value": d})
		}
		status := "ready"
		resp := map[string]any{
			"status":         status,
			"identifiers":    ids,
			"authorizations": []string{serverURL + "/authz/1"},
			"finalize":       serverURL + "/order/1/finalize",
		}
		if hasCert {
			resp["status"] = "valid"
			resp["certificate"] = serverURL + "/cert/1"
		}
		_ = json.NewEncoder(w).Encode(resp)
	})
	mux.HandleFunc("/order/1/finalize", func(w http.ResponseWriter, r *http.Request) {
		raw := jwsPayload(r)
		var req struct {
			CSR string `json:"csr"`
		}
		_ = json.Unmarshal(raw, &req)
		csrDER, err := base64.RawURLEncoding.DecodeString(req.CSR)
		if err != nil {
			http.Error(w, "bad csr", http.StatusBadRequest)
			return
		}
		csr, err := x509.ParseCertificateRequest(csrDER)
		if err != nil {
			http.Error(w, "bad csr parse", http.StatusBadRequest)
			return
		}
		serial := issuedCount.Add(1)
		leafTmpl := &x509.Certificate{
			SerialNumber: big.NewInt(int64(serial) + 1000),
			Subject:      pkix.Name{CommonName: csr.DNSNames[0]},
			DNSNames:     csr.DNSNames,
			NotBefore:    time.Now().Add(-time.Minute),
			NotAfter:     time.Now().Add(90 * 24 * time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		}
		leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, csr.PublicKey, caKey)
		if err != nil {
			http.Error(w, "sign error", http.StatusInternalServerError)
			return
		}
		chain := append(
			pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}),
			pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})...,
		)
		mu.Lock()
		lastOrderCert = chain
		mu.Unlock()

		w.Header().Set("Replay-Nonce", fmt.Sprintf("nonce-%d", time.Now().UnixNano()))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":      "valid",
			"certificate": serverURL + "/cert/1",
		})
	})
	mux.HandleFunc("/cert/1", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Replay-Nonce", fmt.Sprintf("nonce-%d", time.Now().UnixNano()))
		w.Header().Set("Content-Type", "application/pem-certificate-chain")
		mu.Lock()
		chain := lastOrderCert
		mu.Unlock()
		_, _ = w.Write(chain)
	})

	srv := httptest.NewTLSServer(mux)
	serverURL = srv.URL
	t.Cleanup(srv.Close)

	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	return srv, pool, &issuedCount
}

func TestCertMagicDNS01IssuanceExportRestartAndRenewal(t *testing.T) {
	srv, pool, issued := startACMEFixture(t)
	base := t.TempDir()
	storageDir := filepath.Join(base, "acme-storage")
	exportDir := filepath.Join(base, "broker-export")

	dnsProv := &memoryDNS01{}
	cfg := Config{
		StorageDir:          storageDir,
		ExportDir:           exportDir,
		ACMECA:              srv.URL + "/dir",
		ACMEEmail:           "ops@example.test",
		TrustedRoots:        pool,
		SkipPropagationWait: true,
	}
	mgr, err := NewManager(cfg)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Initial issuance of wildcard SAN via CertMagic DNS-01.
	res1, err := mgr.Ensure(t.Context(), EnsureRequest{
		Name:        "edge-wildcard",
		DNSNames:    []string{"*.apps.example.test", "apps.example.test"},
		DNSProvider: dnsProv,
	})
	if err != nil {
		t.Fatalf("initial CertMagic Ensure failed: %v", err)
	}
	if !res1.Changed || res1.Generation == "" || !slices.Equal(res1.SANs, []string{"*.apps.example.test", "apps.example.test"}) {
		t.Fatalf("unexpected initial cert result: %+v", res1)
	}
	if issued.Load() != 1 {
		t.Fatalf("expected 1 issuance, got %d", issued.Load())
	}

	// Verify ExportDir contains ONLY edge-wildcard/{gen}/chain.pem, key.pem, and current (no ACME account keys!).
	entries, err := os.ReadDir(exportDir)
	if err != nil || len(entries) != 1 || entries[0].Name() != "edge-wildcard" {
		t.Fatalf("unexpected ExportDir top-level contents: %v, err=%v", entries, err)
	}
	chainPath := filepath.Join(exportDir, "edge-wildcard", res1.Generation, "chain.pem")
	keyPath := filepath.Join(exportDir, "edge-wildcard", res1.Generation, "key.pem")
	if _, err := os.Stat(chainPath); err != nil {
		t.Fatalf("missing exported chain.pem: %v", err)
	}
	if _, err := os.Stat(keyPath); err != nil {
		t.Fatalf("missing exported key.pem: %v", err)
	}

	// 2. Restart recovery: fresh Manager against persisted StorageDir + ExportDir does NOT re-issue.
	mgr2, err := NewManager(cfg)
	if err != nil {
		t.Fatal(err)
	}
	res2, err := mgr2.Ensure(t.Context(), EnsureRequest{
		Name:        "edge-wildcard",
		DNSNames:    []string{"*.apps.example.test", "apps.example.test"},
		DNSProvider: dnsProv,
	})
	if err != nil || res2.Changed || res2.Generation != res1.Generation || issued.Load() != 1 {
		t.Fatalf("restart recovery re-issued or diverged: res2=%+v issued=%d err=%v", res2, issued.Load(), err)
	}

	// 3. Renewal without Git change produces a new matching generation.
	res3, err := mgr2.Ensure(t.Context(), EnsureRequest{
		Name:        "edge-wildcard",
		DNSNames:    []string{"*.apps.example.test", "apps.example.test"},
		DNSProvider: dnsProv,
		ForceRenew:  true,
	})
	if err != nil || !res3.Changed || res3.Generation == res1.Generation || issued.Load() != 2 {
		t.Fatalf("forced renewal did not rotate generation: res3=%+v issued=%d err=%v", res3, issued.Load(), err)
	}
}
