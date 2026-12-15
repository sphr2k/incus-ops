package material

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The production reader asks Doppler only for the selected keys of the named
// config, with the token it is given, and separates denial from outage.
func TestDopplerReaderSelectsKeysAndClassifiesFailures(t *testing.T) {
	const token = "dp.st.fixture." + "0123456789abcdefghijABCDEFGHIJ0123456789ab"
	status := http.StatusOK
	body := map[string]any{"DB_PASS": "db-secret", "API_KEY": "api-secret"}
	var query, authorization string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query, authorization = r.URL.RawQuery, r.Header.Get("Authorization")
		if status != http.StatusOK {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"messages":["synthetic"],"success":false}`))
			return
		}
		_ = json.NewEncoder(w).Encode(body)
	}))
	defer server.Close()
	reader := NewDopplerReader().(*dopplerAPI)
	reader.endpoint, reader.client = server.URL, server.Client()

	values, err := reader.Resolve(t.Context(), "fixture", "test", token, []string{"DB_PASS", "API_KEY", "DB_PASS"})
	if err != nil || len(values) != 2 || values["DB_PASS"] != "db-secret" || values["API_KEY"] != "api-secret" {
		t.Fatalf("resolve = %v, %v", values, err)
	}
	if !strings.Contains(query, "project=fixture") || !strings.Contains(query, "config=test") ||
		!strings.Contains(query, "API_KEY") || !strings.Contains(query, "DB_PASS") || !strings.Contains(authorization, token) {
		t.Fatalf("request did not scope the read: query=%q", query)
	}

	if _, err := reader.Resolve(t.Context(), "fixture", "test", token, []string{"ABSENT"}); !errors.Is(err, ErrSourceMissing) {
		t.Fatalf("missing key returned %v", err)
	}
	if _, err := reader.Resolve(t.Context(), "fixture", "test", "not-a-service-token", []string{"DB_PASS"}); !errors.Is(err, ErrSourceDenied) {
		t.Fatalf("malformed token returned %v", err)
	}
	if _, err := reader.Resolve(t.Context(), "fixture", "test", token, nil); !errors.Is(err, ErrInvalidProjection) {
		t.Fatalf("empty selection returned %v", err)
	}
	for code, want := range map[int]error{
		http.StatusUnauthorized: ErrSourceDenied, http.StatusForbidden: ErrSourceDenied, http.StatusNotFound: ErrSourceDenied,
		http.StatusTooManyRequests: ErrSourceUnavailable, http.StatusServiceUnavailable: ErrSourceUnavailable,
	} {
		status = code
		if _, err := reader.Resolve(t.Context(), "fixture", "test", token, []string{"DB_PASS"}); !errors.Is(err, want) {
			t.Fatalf("status %d returned %v, want %v", code, err, want)
		}
	}
}
