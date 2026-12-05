package broker

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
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
)

func TestDopplerSelectsAndFiltersKeys(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		query := r.URL.Query()
		if r.Method != http.MethodGet || r.URL.Path != "/v3/configs/config/secrets/download" ||
			r.Header.Get("Authorization") != "Bearer synthetic-token" ||
			query.Get("format") != "json" || query.Get("include_dynamic_secrets") != "false" ||
			query.Get("project") != "synthetic-project" || query.Get("config") != "synthetic-config" ||
			query.Get("secrets") != "FIRST,SECOND" || len(query) != 5 {
			t.Error("unexpected Doppler request")
		}
		_, _ = fmt.Fprint(w, `{"FIRST":"line\n2","SECOND":"","UNAUTHORIZED":"synthetic-private"}`)
	}))
	defer server.Close()
	doppler := newDoppler(server.URL, "synthetic-token", server.Client().Transport)
	doppler.project = "synthetic-project"
	doppler.config = "synthetic-config"
	for _, invalid := range [][]string{nil, {"A,B"}, {"A\x00B"}, {strings.Repeat("X", maxSelectionBytes)}} {
		if values, err := doppler.Resolve(t.Context(), invalid); values != nil || !errors.Is(err, errInvalidSelection) {
			t.Fatal("invalid selection accepted")
		}
	}
	values, err := doppler.Resolve(t.Context(), []string{"SECOND", "FIRST", "SECOND"})
	if err != nil || len(values) != 2 || values["FIRST"] != "line\n2" || values["SECOND"] != "" || calls.Load() != 1 {
		t.Fatal("Doppler selection did not match authorized keys")
	}
}

func TestDopplerFailsClosed(t *testing.T) {
	const privateMarker = "synthetic-private-value"
	tests := []struct {
		name string
		code int
		body string
		want error
	}{
		{"unauthorized", 401, privateMarker, ErrProviderDenied},
		{"forbidden", 403, privateMarker, ErrProviderDenied},
		{"not found", 404, privateMarker, ErrProviderDenied},
		{"rate limit", 429, privateMarker, ErrProviderRateLimited},
		{"bad gateway", 502, privateMarker, ErrProviderTransient},
		{"outage", 503, privateMarker, ErrProviderTransient},
		{"gateway timeout", 504, privateMarker, ErrProviderTransient},
		{"client error", 400, privateMarker, ErrProviderUnavailable},
		{"unclassified server error", 500, privateMarker, ErrProviderUnavailable},
		{"malformed", 200, privateMarker, ErrProviderResponse},
		{"duplicate", 200, `{"KEY":"synthetic","KEY":"other"}`, ErrProviderResponse},
		{"oversized", 200, strings.Repeat("x", maxResponseBytes+1), ErrProviderResponse},
		{"absent", 200, `{"EXTRA":"synthetic"}`, ErrSecretMissing},
		{"null", 200, `{"KEY":null}`, ErrSecretMissing},
		{"invalid environment value", 200, `{"KEY":"hello\u0000there"}`, ErrSecretMissing},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(test.code)
				_, _ = fmt.Fprint(w, test.body)
			}))
			defer server.Close()
			doppler := newDoppler(server.URL, "synthetic-token", server.Client().Transport)
			values, err := doppler.Resolve(t.Context(), []string{"KEY"})
			if values != nil || !errors.Is(err, test.want) || strings.Contains(err.Error(), privateMarker) {
				t.Fatal("provider failure escaped its sanitized classification")
			}
			if errors.Is(err, ErrProviderTransient) != (test.want == ErrProviderTransient) {
				t.Fatal("provider failure has incorrect transient classification")
			}
		})
	}
}

func TestDopplerDoesNotFollowRedirect(t *testing.T) {
	destination := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("unexpected redirect followed")
	}))
	defer destination.Close()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, destination.URL, http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	doppler := newDoppler(server.URL, "synthetic-token", server.Client().Transport)
	if values, err := doppler.Resolve(t.Context(), []string{"KEY"}); values != nil || !errors.Is(err, ErrProviderUnavailable) || errors.Is(err, ErrProviderTransient) {
		t.Fatal("redirect was accepted")
	}
}

func TestDopplerHonorsDeadline(t *testing.T) {
	requestStarted := make(chan struct{})
	requestCanceled := make(chan struct{})
	server := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		close(requestStarted)
		<-r.Context().Done()
		close(requestCanceled)
	}))
	defer server.Close()
	doppler := newDoppler(server.URL, "synthetic-token", server.Client().Transport)
	doppler.client.Timeout = 500 * time.Millisecond
	values, err := doppler.Resolve(t.Context(), []string{"KEY"})
	if values != nil || !errors.Is(err, ErrProviderTransient) || !errors.Is(err, ErrProviderUnavailable) {
		t.Fatal("deadline failed to block resolution")
	}
	select {
	case <-requestStarted:
	default:
		t.Fatal("test provider was never called")
	}
	select {
	case <-requestCanceled:
	case <-time.After(5 * time.Second):
		t.Fatal("deadline did not cancel the provider request")
	}

	server.Close()
	var dialer net.Dialer
	doppler.client.Transport = &http.Transport{DialContext: dialer.DialContext}
	if values, err := doppler.Resolve(context.Background(), []string{"KEY"}); values != nil || !errors.Is(err, ErrProviderUnavailable) || errors.Is(err, ErrProviderTransient) {
		t.Fatal("connection failure escaped its sanitized classification")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if values, err := doppler.Resolve(ctx, []string{"KEY"}); values != nil || !errors.Is(err, ErrProviderUnavailable) || errors.Is(err, ErrProviderTransient) {
		t.Fatal("caller cancellation was treated as a provider outage")
	}
}

func TestDopplerCancelsInFlightRequest(t *testing.T) {
	requestStarted := make(chan struct{})
	requestCanceled := make(chan struct{})
	server := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		close(requestStarted)
		<-r.Context().Done()
		close(requestCanceled)
	}))
	defer server.Close()

	doppler := newDoppler(server.URL, "synthetic-token", server.Client().Transport)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	resolved := make(chan error, 1)
	go func() {
		_, err := doppler.Resolve(ctx, []string{"KEY"})
		resolved <- err
	}()

	select {
	case <-requestStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("Doppler request did not start")
	}
	cancel()

	select {
	case err := <-resolved:
		if !errors.Is(err, ErrProviderUnavailable) || errors.Is(err, ErrProviderTransient) {
			t.Fatalf("caller cancellation was not classified correctly: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Doppler resolution did not return after caller cancellation")
	}

	select {
	case <-requestCanceled:
	case <-time.After(5 * time.Second):
		t.Fatal("caller cancellation did not reach Doppler")
	}
}

func TestDopplerRejectsUntrustedTLSWithoutTransientClassification(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("request reached an untrusted provider")
	}))
	defer server.Close()
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: x509.NewCertPool(), MinVersion: tls.VersionTLS12}}
	doppler := newDoppler(server.URL, "synthetic-token", transport)
	if values, err := doppler.Resolve(t.Context(), []string{"KEY"}); values != nil || !errors.Is(err, ErrProviderUnavailable) || errors.Is(err, ErrProviderTransient) {
		t.Fatal("TLS trust failure was treated as a provider outage")
	}
}

func TestOpenDopplerRequiresPrivateScopedToken(t *testing.T) {
	path := filepath.Join(t.TempDir(), "credential")
	for _, test := range []struct {
		content string
		perm    os.FileMode
		valid   bool
	}{
		{"dp.st.dev." + strings.Repeat("a", 40) + "\n", 0o600, true},
		{"dp.st.dev." + strings.Repeat("a", 40) + "\n", 0o644, false},
		{"dp.pt." + strings.Repeat("a", 40), 0o600, false},
		{"dp.st." + strings.Repeat("a", 40) + "\nBearer injected", 0o600, false},
	} {
		if err := os.WriteFile(path, []byte(test.content), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, test.perm); err != nil {
			t.Fatal(err)
		}
		provider, err := OpenDoppler(path)
		if test.valid != (err == nil && provider != nil) || err != nil && err != errCredential {
			t.Fatal("unexpected credential validation")
		}
	}
	if err := os.Symlink(path, path+".link"); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenDoppler(path + ".link"); !errors.Is(err, errCredential) {
		t.Fatal("credential symlink was accepted")
	}
}
