package broker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/time/rate"

	"github.com/sphr2k/incus-ops/internal/policy"
)

const (
	bindingA = "b-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	bindingB = "b-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

type providerFunc func(context.Context, []string) (map[string]string, error)

func (f providerFunc) Resolve(ctx context.Context, keys []string) (map[string]string, error) {
	return f(ctx, keys)
}

func TestResolveIsolatesUnixListeners(t *testing.T) {
	resolver := NewResolver(providerFunc(func(_ context.Context, keys []string) (map[string]string, error) {
		if !reflect.DeepEqual(keys, []string{"ALPHA"}) && !reflect.DeepEqual(keys, []string{"BETA"}) {
			t.Error("provider received keys outside the active binding")
		}
		return map[string]string{"ALPHA": "synthetic-a", "BETA": "synthetic-b", "UNBOUND": "synthetic-private"}, nil
	}))
	a := bind(t, resolver, bindingA, map[string]string{"VALUE": "ALPHA", "ANOTHER": "ALPHA"})
	b := bind(t, resolver, bindingB, map[string]string{"VALUE": "BETA"})
	aClient, _ := unixClient(t, a)
	bClient, _ := unixClient(t, b)

	bad := post(t, aClient, `{"bindingId":"`+bindingB+`","keys":["BETA"]}`)
	if bad.StatusCode != http.StatusBadRequest {
		t.Fatal("client-supplied identity or key selection accepted")
	}
	_ = bad.Body.Close()
	for _, test := range []struct {
		client *http.Client
		id     string
		values map[string]string
	}{
		{aClient, bindingA, map[string]string{"VALUE": "synthetic-a", "ANOTHER": "synthetic-a"}},
		{bClient, bindingB, map[string]string{"VALUE": "synthetic-b"}},
	} {
		response := post(t, test.client, `{ }`)
		var got policy.Resolution
		err := json.NewDecoder(response.Body).Decode(&got)
		_ = response.Body.Close()
		if err != nil || response.StatusCode != http.StatusOK || response.Header.Get("Cache-Control") != "no-store" ||
			got.Version != 1 || got.Generation != 42 || got.BindingID != test.id || !reflect.DeepEqual(got.Env, test.values) {
			t.Fatal("unexpected response for binding")
		}
	}
}

func TestRevokeCancelsAndSuppressesInFlightValue(t *testing.T) {
	started := make(chan struct{})
	canceled := make(chan struct{})
	resolver := NewResolver(providerFunc(func(ctx context.Context, _ []string) (map[string]string, error) {
		close(started)
		<-ctx.Done()
		close(canceled)
		return map[string]string{"ALPHA": "synthetic-private"}, nil
	}))
	binding := bind(t, resolver, bindingA, map[string]string{"VALUE": "ALPHA"})
	response := httptest.NewRecorder()
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		binding.ServeHTTP(response, httptest.NewRequest(http.MethodPost, resolvePath, strings.NewReader(`{}`)))
	}()
	await(t, started)
	binding.Revoke()
	await(t, canceled)
	await(t, finished)
	if response.Code != http.StatusForbidden || !strings.Contains(response.Body.String(), "BINDING_REVOKED") ||
		strings.Contains(response.Body.String(), "synthetic-private") {
		t.Fatal("in-flight request served a revoked value")
	}
	binding.ServeHTTP(response, httptest.NewRequest(http.MethodPost, resolvePath, strings.NewReader(`{}`)))
	if strings.Count(response.Body.String(), "BINDING_REVOKED") != 2 {
		t.Fatal("revoked listener accepted a new request")
	}
}

func TestResolveBoundsAndSanitizesFailures(t *testing.T) {
	const privateMarker = "synthetic-private"
	for _, test := range []struct {
		name   string
		err    error
		values map[string]string
		status int
		code   string
	}{
		{"provider diagnostic", errors.New(privateMarker), nil, 503, "PROVIDER_UNAVAILABLE"},
		{"transient provider outage", ErrProviderTransient, nil, 503, "PROVIDER_UNAVAILABLE"},
		{"rate limit", ErrProviderRateLimited, nil, 429, "RATE_LIMITED"},
		{"missing key", nil, map[string]string{"UNBOUND": privateMarker}, 503, "SECRET_MISSING"},
		{"injection larger than response budget", nil, map[string]string{"ALPHA": strings.Repeat("<", maxResponseBytes)}, 503, "PROVIDER_UNAVAILABLE"},
	} {
		t.Run(test.name, func(t *testing.T) {
			resolver := NewResolver(providerFunc(func(context.Context, []string) (map[string]string, error) {
				return test.values, test.err
			}))
			binding := bind(t, resolver, bindingA, map[string]string{"VALUE": "ALPHA"})
			for _, body := range []string{"null", "[]", `{} {}`, strings.Repeat(" ", maxRequestBytes) + "{}"} {
				response := httptest.NewRecorder()
				binding.ServeHTTP(response, httptest.NewRequest(http.MethodPost, resolvePath, strings.NewReader(body)))
				if response.Code != http.StatusBadRequest {
					t.Fatal("malformed or oversized request accepted")
				}
			}
			response := httptest.NewRecorder()
			binding.ServeHTTP(response, httptest.NewRequest(http.MethodPost, resolvePath, strings.NewReader(`{}`)))
			if response.Code != test.status || !strings.Contains(response.Body.String(), test.code) ||
				strings.Contains(response.Body.String(), privateMarker) {
				t.Fatal("unexpected error response")
			}
		})
	}
}

func TestResolveLimitsOneBindingWithoutBlockingAnother(t *testing.T) {
	resolver := NewResolver(providerFunc(func(context.Context, []string) (map[string]string, error) {
		return map[string]string{"KEY": "synthetic"}, nil
	}))
	a := bind(t, resolver, bindingA, map[string]string{"VALUE": "KEY"})
	b := bind(t, resolver, bindingB, map[string]string{"VALUE": "KEY"})
	// No refill during the test, regardless of scheduling.
	a.limiter = rate.NewLimiter(0, maxBindingRequests)
	for range maxBindingRequests {
		response := httptest.NewRecorder()
		a.ServeHTTP(response, httptest.NewRequest(http.MethodPost, resolvePath, strings.NewReader(`{}`)))
		if response.Code != http.StatusOK {
			t.Fatal("configured burst was rejected")
		}
	}
	response := httptest.NewRecorder()
	a.ServeHTTP(response, httptest.NewRequest(http.MethodPost, resolvePath, strings.NewReader(`{}`)))
	if response.Code != http.StatusTooManyRequests {
		t.Fatal("exhausted binding exceeded its request budget")
	}
	response = httptest.NewRecorder()
	b.ServeHTTP(response, httptest.NewRequest(http.MethodPost, resolvePath, strings.NewReader(`{}`)))
	if response.Code != http.StatusOK {
		t.Fatal("another binding was affected by the exhausted request budget")
	}
}

func TestResolveLimitsAggregateRequestRate(t *testing.T) {
	resolver := NewResolver(providerFunc(func(context.Context, []string) (map[string]string, error) {
		return map[string]string{"KEY": "synthetic"}, nil
	}))
	resolver.limiter = rate.NewLimiter(0, maxBrokerRequests)
	for index := range maxBrokerRequests + 1 {
		binding := bind(t, resolver, fmt.Sprintf("b-%032x", index), map[string]string{"VALUE": "KEY"})
		response := httptest.NewRecorder()
		binding.ServeHTTP(response, httptest.NewRequest(http.MethodPost, resolvePath, strings.NewReader(`{}`)))
		want := http.StatusOK
		if index == maxBrokerRequests {
			want = http.StatusTooManyRequests
		}
		if response.Code != want {
			t.Fatalf("aggregate request %d returned %d, want %d", index+1, response.Code, want)
		}
	}
}

func TestResolveRejectsWhenEitherConcurrencyLimitIsFull(t *testing.T) {
	for _, scope := range []string{"binding", "broker"} {
		t.Run(scope, func(t *testing.T) {
			resolver := NewResolver(providerFunc(func(context.Context, []string) (map[string]string, error) {
				t.Fatal("request exceeded concurrency limit")
				return nil, ErrSecretMissing
			}))
			binding := bind(t, resolver, bindingA, map[string]string{"VALUE": "KEY"})
			slots := binding.slots
			if scope == "broker" {
				slots = resolver.slots
			}
			for range cap(slots) {
				slots <- struct{}{}
			}
			response := httptest.NewRecorder()
			binding.ServeHTTP(response, httptest.NewRequest(http.MethodPost, resolvePath, strings.NewReader(`{}`)))
			if response.Code != http.StatusTooManyRequests || !strings.Contains(response.Body.String(), policy.RateLimited) {
				t.Fatalf("saturated concurrency returned %d, want 429 RATE_LIMITED", response.Code)
			}
		})
	}
}

func TestRevocationInterruptsStalledUnixRequest(t *testing.T) {
	resolver := NewResolver(providerFunc(func(context.Context, []string) (map[string]string, error) {
		t.Error("incomplete request reached the provider")
		return nil, ErrSecretMissing
	}))
	binding := bind(t, resolver, bindingA, map[string]string{"VALUE": "KEY"})
	started, finished := make(chan struct{}), make(chan struct{})
	_, socket := unixClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(finished)
		r.Body = &signalingBody{ReadCloser: r.Body, reading: started}
		binding.ServeHTTP(w, r)
	}))
	conn, err := net.DialTimeout("unix", socket, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := io.WriteString(conn, "POST /v1/resolve HTTP/1.1\r\nHost: unix\r\nContent-Length: 2\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	await(t, started)
	if len(resolver.slots) != 0 {
		t.Fatal("incomplete request holds shared capacity")
	}
	binding.Revoke()
	select {
	case <-finished:
	case <-time.After(bodyReadTimeout / 2):
		t.Fatal("revocation left the Unix request blocked reading its body")
	}
}

type signalingBody struct {
	io.ReadCloser
	reading chan struct{}
	once    sync.Once
}

func (body *signalingBody) Read(buf []byte) (int, error) {
	body.once.Do(func() { close(body.reading) })
	return body.ReadCloser.Read(buf)
}

func bind(t *testing.T, resolver *Resolver, id string, env map[string]string) *Binding {
	t.Helper()
	binding, err := resolver.Bind(id, 42, env)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(binding.Revoke)
	return binding
}

func unixClient(t *testing.T, handler http.Handler) (*http.Client, string) {
	t.Helper()
	// Use a short directory because sockaddr_un has a platform-specific path limit.
	dir, err := os.MkdirTemp("/tmp", "incus-ops-socket-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(dir) })
	socket := filepath.Join(dir, "s.sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: handler, ReadHeaderTimeout: time.Second, WriteTimeout: time.Second}
	go func() {
		if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
			t.Error("Unix test listener failed")
		}
	}()
	t.Cleanup(func() {
		_ = server.Close()
		_ = listener.Close()
	})
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var dialer net.Dialer
		return dialer.DialContext(ctx, "unix", socket)
	}}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport, Timeout: 5 * time.Second}, socket
}

func post(t *testing.T, client *http.Client, payload string) *http.Response {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://unix"+resolvePath, strings.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("Unix HTTP request failed: %v", err)
	}
	t.Cleanup(func() { _ = response.Body.Close() })
	return response
}

func await(t *testing.T, signal <-chan struct{}) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for broker")
	}
}
