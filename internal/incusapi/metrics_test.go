package incusapi

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestProjectMetricsUsesPinnedAPIAndKeepsOnlyProjectSamples(t *testing.T) {
	cfg := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/1.0":
			reply(w, map[string]any{"auth": "trusted", "api_extensions": []string{"metrics"}})
		case "/1.0/metrics":
			_, _ = io.WriteString(w, `# TYPE incus_cpu_seconds_total counter
incus_cpu_seconds_total{project="lab",name="wanted"} 1
incus_cpu_seconds_total{project="another",name="foreign"} 2
# TYPE incus_uptime_seconds gauge
incus_uptime_seconds 900
`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	client, err := Connect(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	samples, err := client.ProjectMetrics(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	got := string(samples)
	if !strings.Contains(got, `incus_cpu_seconds_total{project="lab",name="wanted"} 1`) ||
		strings.Contains(got, "foreign") || strings.Contains(got, "incus_uptime_seconds") {
		t.Fatalf("unexpected project scrape: %s", got)
	}
}
