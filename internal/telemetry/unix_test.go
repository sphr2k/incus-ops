package telemetry

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestIncusMetricsSocketAcceptsOnlyTheScrape(t *testing.T) {
	dir, err := os.MkdirTemp("", "ops-metrics-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "metrics.sock")
	var calls atomic.Int32
	stop := StartIncusSocket(t.Context(), path, func(context.Context) ([]byte, error) {
		calls.Add(1)
		return []byte("incus_test_metrics 1\n"), nil
	}, io.Discard)
	t.Cleanup(stop)

	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", path)
	}}
	t.Cleanup(transport.CloseIdleConnections)
	client := &http.Client{Transport: transport, Timeout: time.Second}
	for _, probe := range []struct {
		method, path string
		code         int
	}{
		{http.MethodGet, "/metrics", http.StatusOK},
		{http.MethodGet, "/metrics?project=another", http.StatusNotFound},
		{http.MethodGet, "/1.0/instances", http.StatusNotFound},
		{http.MethodPost, "/metrics", http.StatusMethodNotAllowed},
	} {
		req, err := http.NewRequest(probe.method, "http://unix"+probe.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil || resp.StatusCode != probe.code || (probe.code == 200 && string(body) != "incus_test_metrics 1\n") {
			t.Fatalf("%s %s returned %d and %q (%v)", probe.method, probe.path, resp.StatusCode, body, readErr)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("%d upstream calls for one accepted request", calls.Load())
	}
	stop()
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("socket not removed: %v", err)
	}
}
