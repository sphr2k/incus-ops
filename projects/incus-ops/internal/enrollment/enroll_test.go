package enrollment

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/lxc/incus/v7/shared/api"
)

type socketFixture struct {
	pin, listener string
	entries       []api.Certificate
	writes        int
}

func (s *socketFixture) request(_ context.Context, method, path, etag string, input, output any) (string, error) {
	switch {
	case method == http.MethodGet && path == "/1.0":
		server := output.(*api.Server)
		server.Auth = "trusted"
		server.Environment.Certificate = s.pin
		server.Config = api.ConfigMap{"core.https_address": s.listener}
		return `"fixture"`, nil
	case method == http.MethodGet && path == "/1.0/certificates?recursion=1":
		*output.(*[]api.Certificate) = s.entries
	case method == http.MethodPost && path == "/1.0/certificates":
		cert := input.(api.CertificatesPost)
		der, remainder := pem.Decode([]byte("-----BEGIN CERTIFICATE-----\n" + cert.Certificate + "\n-----END CERTIFICATE-----"))
		if der == nil || len(remainder) > 0 {
			return "", errors.New("certificate write did not carry a public certificate")
		}
		sum := sha256.Sum256(der.Bytes)
		s.entries = append(s.entries, api.Certificate{CertificatePut: cert.CertificatePut, Fingerprint: hex.EncodeToString(sum[:])})
		s.writes++
	case method == http.MethodPatch && path == "/1.0":
		if etag != `"fixture"` || s.listener != "" {
			return "", errors.New("missing atomic listener precondition")
		}
		s.listener = input.(api.ServerPut).Config["core.https_address"]
		s.writes++
	default:
		return "", errors.New("unexpected socket request")
	}
	return "", nil
}

func fixtureCertificate(t *testing.T, serial int64) (*x509.Certificate, []byte) {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(serial), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	raw := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	cert, err := parseCertificate(raw)
	if err != nil {
		t.Fatal(err)
	}
	return cert, raw
}

func TestEnrollmentReusesTrustAndListener(t *testing.T) {
	operator, _ := fixtureCertificate(t, 1)
	_, pin := fixtureCertificate(t, 2)
	_, other := fixtureCertificate(t, 3)
	socket := &socketFixture{pin: string(pin), entries: []api.Certificate{}}
	for range 2 {
		got, err := prepare(t.Context(), socket, "10.3.2.1:8443", "operator", operator, pin)
		if err != nil || string(got) != string(pin) {
			t.Fatalf("enrollment failed: %v", err)
		}
	}
	if len(socket.entries) != 1 || socket.writes != 2 {
		t.Fatalf("retry modified server trust or listener: %d writes", socket.writes)
	}
	if _, err := prepare(t.Context(), socket, "10.3.2.1:8443", "operator", operator, other); err == nil || socket.writes != 2 {
		t.Fatal("an unexpected server pin allowed changes")
	}
	if _, err := prepare(t.Context(), socket, "10.3.2.2:8443", "operator", operator, pin); err == nil || socket.writes != 2 {
		t.Fatal("enrollment replaced a different listener")
	}
}

func TestLocalSocketResponsePreservesChunkedMetadataAndETag(t *testing.T) {
	body := `{"type":"sync","metadata":{"auth":"trusted"}}`
	raw := fmt.Sprintf("HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nETag: \"fixture\"\r\n\r\n%x\r\n%s\r\n0\r\n\r\n", len(body), body)
	var server api.Server
	etag, err := readLocalResponse(strings.NewReader(raw), http.MethodGet, &server)
	if err != nil || etag != `"fixture"` || server.Auth != "trusted" {
		t.Fatalf("could not read the conditional socket response: %q, %v", etag, err)
	}
}

func TestInspectPlanReadOnlyAndBlockers(t *testing.T) {
	operator, _ := fixtureCertificate(t, 1)
	_, pin := fixtureCertificate(t, 2)
	_, other := fixtureCertificate(t, 3)

	cfg := Options{
		SSHHost:   "10.3.2.1",
		Endpoint:  "https://10.3.2.1:8443",
		Listener:  "10.3.2.1:8443",
		Name:      "incus-ops-operator",
		ServerPin: "/tmp/server.crt",
	}

	// Fresh host: create pin, create trust, update listener, zero writes
	socket := &socketFixture{pin: string(pin), entries: []api.Certificate{}}
	review, err := inspect(t.Context(), socket, cfg, operator, nil)
	if err != nil {
		t.Fatalf("inspect failed: %v", err)
	}
	if socket.writes != 0 {
		t.Fatalf("inspect mutated socket: %d writes", socket.writes)
	}
	if review.Blocked || len(review.Changes) != 3 {
		t.Fatalf("unexpected fresh review: %+v", review)
	}
	if review.Changes[0].Action != "create" || review.Changes[1].Action != "create" || review.Changes[2].Action != "update" {
		t.Fatalf("unexpected fresh actions: %+v", review.Changes)
	}

	// Already converged host: all unchanged
	if _, err := prepare(t.Context(), socket, cfg.Listener, cfg.Name, operator, pin); err != nil {
		t.Fatalf("prepare failed: %v", err)
	}
	writesAfterPrepare := socket.writes
	review, err = inspect(t.Context(), socket, cfg, operator, pin)
	if err != nil {
		t.Fatalf("inspect converged failed: %v", err)
	}
	if socket.writes != writesAfterPrepare || review.Blocked {
		t.Fatalf("unexpected converged review: writes=%d review=%+v", socket.writes, review)
	}
	for _, ch := range review.Changes {
		if ch.Action != "unchanged" {
			t.Fatalf("expected unchanged, got %+v", ch)
		}
	}

	// Mismatched pin + different listener: blocked without writes
	badCfg := cfg
	badCfg.Listener = "10.3.2.2:8443"
	review, err = inspect(t.Context(), socket, badCfg, operator, other)
	if err != nil {
		t.Fatalf("inspect blocker failed: %v", err)
	}
	if !review.Blocked || review.Changes[0].Action != "blocked" || review.Changes[2].Action != "blocked" {
		t.Fatalf("expected blockers for pin and listener: %+v", review)
	}
}
