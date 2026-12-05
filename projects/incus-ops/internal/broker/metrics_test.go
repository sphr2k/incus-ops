package broker

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sphr2k/incus-ops/internal/telemetry"
)

func TestBrokerMetricsUseOnlyBoundedOutcomes(t *testing.T) {
	const bindingID = "b-11111111111111111111111111111111"
	const fixtureKey = "SYNTHETIC_PROOF_KEY"
	const fixtureValue = "private-fixture-value"
	const fixtureEnv = "SYNTHETIC_APP_ENV"
	r := NewResolver(providerFunc(func(_ context.Context, keys []string) (map[string]string, error) {
		if len(keys) == 1 && keys[0] == fixtureKey {
			return map[string]string{fixtureKey: fixtureValue}, nil
		}
		return nil, ErrProviderUnavailable
	}))
	r.metrics = telemetry.NewBroker()
	a, err := r.Bind(bindingID, 1, map[string]string{fixtureEnv: fixtureKey})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Revoke()
	b, err := r.Bind("b-22222222222222222222222222222222", 1, map[string]string{fixtureEnv: "SYNTHETIC_MISSING"})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Revoke()
	for _, request := range []struct {
		binding *Binding
		target  string
		status  int
	}{
		{a, resolvePath, http.StatusOK},
		{a, "/arbitrary-test-path", http.StatusBadRequest},
		{b, resolvePath, http.StatusServiceUnavailable},
	} {
		result := httptest.NewRecorder()
		request.binding.ServeHTTP(result, httptest.NewRequest(http.MethodPost, request.target, strings.NewReader("{}")))
		if result.Code != request.status {
			t.Fatalf("unexpected broker status %d, want %d", result.Code, request.status)
		}
	}
	result := httptest.NewRecorder()
	r.metrics.Handler().ServeHTTP(result, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body := result.Body.String()
	for _, value := range []string{bindingID, fixtureKey, fixtureValue, fixtureEnv, "arbitrary-test-path"} {
		if strings.Contains(body, value) {
			t.Errorf("unexpected per-request information in metrics")
		}
	}
	for _, outcome := range []string{"success", "provider_unavailable", "invalid_request"} {
		if !strings.Contains(body, `incus_ops_broker_requests_total{outcome="`+outcome+`"} 1`+"\n") {
			t.Errorf("expected counter for outcome %q", outcome)
		}
	}
}
