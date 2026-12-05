package telemetry

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestMetricsExposeOnlyRoleAndBoundedOutcomes(t *testing.T) {
	r := NewReconcile()
	r.Attempt(time.Now(), true, true)
	r.Attempt(time.Now(), false, true)
	r.Attempt(time.Now(), false, false)
	r.Source(true, time.Unix(12345, 0))
	r.Source(false, time.Unix(12346, 0))
	r.ObserverConnected(true)
	r.ObserverResync(true)
	r.ObserverResync(false)
	r.Operation(time.Now(), false)
	r.Pending(2)
	scrape(t, r.Handler(), []string{
		`incus_ops_reconcile_attempts_total{outcome="success"} 1`,
		`incus_ops_reconcile_attempts_total{outcome="error"} 1`,
		`incus_ops_reconcile_attempts_total{outcome="skipped"} 1`,
		`incus_ops_native_operation_duration_seconds_count{outcome="error"} 1`,
		`incus_ops_source_fresh 0`,
		`incus_ops_source_last_verified_timestamp_seconds 12345`,
		`incus_ops_observer_connected 1`,
		`incus_ops_observer_resyncs_total{outcome="success"} 1`,
		`incus_ops_observer_resyncs_total{outcome="error"} 1`,
		`incus_ops_pending_operations 2`,
	}, "incus_ops_broker_", "go_goroutines", "process_")

	b := NewBroker()
	b.Request(time.Now(), BrokerSuccess)
	b.Request(time.Now(), BrokerProviderUnavailable)
	b.Request(time.Now(), BrokerOutcome(200))
	scrape(t, b.Handler(), []string{
		`incus_ops_broker_requests_total{outcome="success"} 1`,
		`incus_ops_broker_requests_total{outcome="provider_unavailable"} 1`,
		`incus_ops_broker_request_duration_seconds_count{outcome="provider_unavailable"} 1`,
	}, "incus_ops_source_", "go_goroutines", "process_", `outcome=""`)
}

func TestMetricsListenerRejectsPublicBindsAndToleratesBindFailure(t *testing.T) {
	for _, address := range []string{"127.0.0.1:19090", "10.5.0.1:19090", "[::1]:19090", "[fd00::1]:19090"} {
		if err := ValidateAddress(address); err != nil {
			t.Errorf("private address %q rejected: %v", address, err)
		}
	}
	for _, address := range []string{"0.0.0.0:19090", "[::]:19090", ":19090", "203.0.113.1:19090", "localhost:19090", "127.0.0.1"} {
		if err := ValidateAddress(address); err == nil {
			t.Errorf("non-private or ambiguous address %q accepted", address)
		}
	}

	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = occupied.Close() }()
	address := occupied.Addr().String()
	b := NewBroker()
	var messages strings.Builder
	stop := Start(context.Background(), address, b.Handler(), &messages)
	defer stop()
	b.Request(time.Now(), BrokerSuccess)
	if messages.String() != "metrics listener unavailable\n" {
		t.Fatalf("unexpected metrics listener diagnostic: %q", messages.String())
	}
	scrape(t, b.Handler(), []string{`incus_ops_broker_requests_total{outcome="success"} 1`}, address)
}

func TestMetricsHandlerOnlyServesGETMetrics(t *testing.T) {
	handler := NewBroker().Handler()
	for _, request := range []struct {
		method, path string
		want         int
	}{
		{http.MethodGet, "/", http.StatusNotFound},
		{http.MethodPost, "/metrics", http.StatusMethodNotAllowed},
		{http.MethodGet, "/metrics", http.StatusOK},
	} {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest(request.method, request.path, nil))
		if recorder.Code != request.want {
			t.Errorf("%s %s returned %d, want %d", request.method, request.path, recorder.Code, request.want)
		}
	}
}

func scrape(t *testing.T, handler http.Handler, want []string, absent ...string) {
	t.Helper()
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	result := recorder.Result()
	defer func() { _ = result.Body.Close() }()
	if result.StatusCode != http.StatusOK {
		t.Fatalf("unexpected metrics response HTTP %d", result.StatusCode)
	}
	body, err := io.ReadAll(result.Body)
	if err != nil {
		t.Fatal(err)
	}
	for _, sample := range want {
		if !strings.Contains(string(body), sample+"\n") {
			t.Errorf("metrics missing %s", sample)
		}
	}
	for _, value := range absent {
		if strings.Contains(string(body), value) {
			t.Errorf("unexpected value in metrics: %s", value)
		}
	}
}
