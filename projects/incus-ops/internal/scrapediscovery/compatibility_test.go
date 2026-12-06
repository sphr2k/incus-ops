package scrapediscovery

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
)

// Run with the pinned release binaries from the monitoring example.
func TestPinnedScraperFileDiscovery(t *testing.T) {
	prometheus, victoria := os.Getenv("INCUS_TEST_PROMETHEUS"), os.Getenv("INCUS_TEST_VICTORIAMETRICS")
	if prometheus == "" || victoria == "" {
		t.Skip("requires pinned Prometheus and VictoriaMetrics binaries")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()

	type observedScrape struct {
		agent string
		path  string
		time  time.Time
	}
	requests := make(chan observedScrape, 128)
	app := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		select {
		case requests <- observedScrape{agent: r.UserAgent(), path: r.URL.Path, time: started}:
		default:
		}
		if r.URL.Path == "/fixture/slow" {
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
			return
		}
		if r.URL.Path != "/fixture/metrics" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		_, _ = fmt.Fprintln(w, "incus_fixture_sample 42")
	}))
	defer app.Close()

	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	publish := func(targets []manifest.ScrapeTarget) {
		t.Helper()
		raw, err := Render(targets, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := policy.WriteFile(root, "targets.json", raw, 0644); err != nil {
			t.Fatal(err)
		}
	}
	publish(nil)
	ca := filepath.Join(dir, "fixture.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{
		Type: "CERTIFICATE", Bytes: app.Certificate().Raw,
	}), 0600); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(dir, "scrape.yml")
	data := fmt.Sprintf(`scrape_configs:
  - job_name: fixture-file
    scrape_interval: 1m
    scrape_timeout: 30s
    tls_config:
      ca_file: %q
    file_sd_configs:
      - files: [%q]
`, ca, filepath.Join(dir, "targets.json"))
	if err := os.WriteFile(config, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}

	start := func(name, binary, version, versionFlag string, args func(string) []string) string {
		t.Helper()
		out, err := exec.CommandContext(ctx, binary, versionFlag).CombinedOutput()
		if err != nil || !strings.Contains(string(out), version) {
			t.Fatalf("%s version: %s (%v)", name, out, err)
		}
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		address := listener.Addr().String()
		_ = listener.Close()
		log, err := os.Create(filepath.Join(dir, name+".log"))
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(ctx, binary, args(address)...)
		cmd.Stdout, cmd.Stderr = log, log
		if err := cmd.Start(); err != nil {
			_ = log.Close()
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			_ = log.Close()
			if t.Failed() {
				info, _ := os.ReadFile(log.Name())
				t.Logf("%s output:\n%s", name, info)
			}
		})
		return "http://" + address
	}
	prom := start("prometheus", prometheus, "3.5.0", "--version", func(address string) []string {
		return []string{"--config.file=" + config, "--storage.tsdb.path=" + filepath.Join(dir, "prom"), "--web.listen-address=" + address}
	})
	vm := start("victoria", victoria, "v1.157.0", "-version", func(address string) []string {
		return []string{"-promscrape.config=" + config, "-storageDataPath=" + filepath.Join(dir, "vm"),
			"-httpListenAddr=" + address, "-promscrape.fileSDCheckInterval=1s", "-search.latencyOffset=0s", "-inmemoryDataFlushInterval=1s"}
	})
	client := &http.Client{Timeout: time.Second}
	read := func(address string, value any) bool {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
		if err != nil {
			return false
		}
		res, err := client.Do(req)
		if err != nil {
			return false
		}
		defer func() { _ = res.Body.Close() }()
		return res.StatusCode == http.StatusOK && json.NewDecoder(res.Body).Decode(value) == nil
	}
	await := func(label string, predicate func() bool) {
		t.Helper()
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		for !predicate() {
			select {
			case <-ticker.C:
			case <-ctx.Done():
				t.Fatalf("timed out waiting for %s", label)
			}
		}
	}

	activeTargets := func(address string) ([]json.RawMessage, bool) {
		var result struct {
			Data struct {
				ActiveTargets *[]json.RawMessage
			}
		}
		if !read(address+"/api/v1/targets", &result) || result.Data.ActiveTargets == nil {
			return nil, false
		}
		return *result.Data.ActiveTargets, true
	}
	awaitEmpty := func(phase, address string) {
		t.Helper()
		await(address+" "+phase, func() bool {
			targets, ok := activeTargets(address)
			return ok && len(targets) == 0
		})
	}
	for _, address := range []string{prom, vm} {
		awaitEmpty("initial empty discovery", address)
	}

	targets := []manifest.ScrapeTarget{{
		Metadata: manifest.Metadata{Project: "fixture", Name: "application"},
		Spec:     manifest.ScrapeTargetSpec{Endpoint: app.URL + "/fixture/metrics", Interval: "2s", Timeout: "1s"},
	}}
	publish(targets)
	for _, address := range []string{prom, vm} {
		await(address+" fixture sample", func() bool {
			var result struct {
				Data struct {
					Result []struct {
						Metric map[string]string
						Value  []any
					}
				}
			}
			if !read(address+"/api/v1/query?query=incus_fixture_sample", &result) || len(result.Data.Result) != 1 {
				return false
			}
			sample := result.Data.Result[0]
			return len(sample.Value) == 2 && sample.Value[1] == "42" &&
				sample.Metric["job"] == "application" && sample.Metric["instance"] == "fixture/application"
		})
	}
	// Both clients must repeat successful requests on the generated cadence,
	// which differs from the shared job's one-minute fallback.
	first := make(map[string]time.Time)
	cadence := make(map[string]bool)
	await("both scrapers applying the two-second interval", func() bool {
		for {
			select {
			case request := <-requests:
				if request.path != "/fixture/metrics" {
					continue
				}
				if previous, ok := first[request.agent]; ok {
					elapsed := request.time.Sub(previous)
					if elapsed >= time.Second && elapsed <= 4*time.Second {
						cadence[request.agent] = true
					}
				}
				first[request.agent] = request.time
			default:
				return len(cadence) == 2
			}
		}
	})

	targets[0].Spec.Endpoint = app.URL + "/fixture/slow"
	publish(targets)
	for _, address := range []string{prom, vm} {
		await(address+" reporting a timed-out scrape", func() bool {
			actual, ok := activeTargets(address)
			if !ok || len(actual) != 1 {
				return false
			}
			var status struct {
				ScrapeURL          string
				LastError          string
				LastScrapeDuration float64
			}
			return json.Unmarshal(actual[0], &status) == nil &&
				status.ScrapeURL == targets[0].Spec.Endpoint && status.LastError != "" &&
				status.LastScrapeDuration >= 0.5 && status.LastScrapeDuration < 3
		})
	}
	publish(nil)
	for _, address := range []string{prom, vm} {
		awaitEmpty("target removal", address)
	}
}
