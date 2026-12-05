package broker

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sphr2k/incus-ops/internal/policy"
)

func TestDopplerSnapshotFreshnessAndScope(t *testing.T) {
	var requests atomic.Int32
	var status atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := requests.Add(1)
		query := r.URL.Query()
		if query.Has("secrets") || query.Get("include_dynamic_secrets") != "false" || query.Get("project") != "test" {
			t.Error("unexpected config snapshot request")
		}
		if code := status.Load(); code != 0 {
			w.WriteHeader(int(code))
			return
		}
		_, _ = fmt.Fprintf(w, `{"PUBLIC":%q,"PRIVATE":"other-grant"}`, fmt.Sprintf("%s-%d", query.Get("config"), n))
	}))
	defer server.Close()
	var cache dopplerSnapshots
	source := policy.DopplerSource{Project: "test", Config: "prd", MaxAge: time.Minute}
	provider := newDoppler(server.URL, "synthetic-token", server.Client().Transport)
	provider.project, provider.config = source.Project, source.Config
	ctx := t.Context()
	check := func(want string, since time.Time) {
		t.Helper()
		got, err := cache.resolve(ctx, source, provider, []string{"PUBLIC"}, since)
		if err != nil || len(got) != 1 || got["PUBLIC"] != want {
			t.Fatalf("snapshot did not return exactly the granted values: %v", err)
		}
	}
	check("prd-1", time.Time{})
	check("prd-1", time.Time{})
	if got, err := cache.resolve(ctx, source, provider, []string{"PRIVATE"}, time.Time{}); err != nil || got["PRIVATE"] != "other-grant" {
		t.Fatal("snapshot could not serve a different explicitly granted key")
	}

	round := time.Now()
	check("prd-2", round)
	check("prd-2", round)
	check("prd-2", time.Time{})

	provider.token = "rotated-token"
	check("prd-3", time.Time{})
	other := source
	other.Config = "staging"
	staging := *provider
	staging.config = other.Config
	if got, err := cache.resolve(ctx, other, &staging, []string{"PUBLIC"}, time.Time{}); err != nil || got["PUBLIC"] != "staging-4" {
		t.Fatal("another config reused the production snapshot")
	}
	cache.sources[source].fetched = time.Now().Add(-source.MaxAge)
	if requests.Load() != 4 {
		t.Fatal("expired cache was refreshed without a read")
	}
	status.Store(http.StatusBadGateway)
	if got, err := cache.resolve(ctx, source, provider, []string{"PUBLIC"}, time.Time{}); got != nil || !errors.Is(err, ErrProviderTransient) {
		t.Fatal("failed refresh delivered an expired snapshot")
	}
	status.Store(0)
	check("prd-6", time.Time{})

	cache.retain([]policy.Binding{{Outputs: map[string]policy.Projection{"selected": {Source: policy.ProviderSource{Doppler: &other}}}}})
	if len(cache.sources) != 1 || cache.sources[other] == nil {
		t.Fatal("cache retained a source outside the active policy")
	}
}

func TestDopplerSnapshotCoalescesConcurrentReads(t *testing.T) {
	var calls atomic.Int32
	started := make(chan struct{})
	unblock := make(chan struct{})
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			close(started)
		}
		<-unblock
		_, _ = fmt.Fprint(w, `{"KEY":"synthetic"}`)
	}))
	defer server.Close()
	source := policy.DopplerSource{MaxAge: time.Minute}
	provider := newDoppler(server.URL, "synthetic-token", server.Client().Transport)
	var cache dopplerSnapshots
	var readers sync.WaitGroup
	for range 8 {
		readers.Go(func() {
			got, err := cache.resolve(t.Context(), source, provider, []string{"KEY"}, time.Time{})
			if err != nil || got["KEY"] != "synthetic" {
				t.Errorf("shared fetch failed: %v", err)
			}
		})
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Error("snapshot download did not start")
	}
	close(unblock)
	readers.Wait()
	if calls.Load() != 1 {
		t.Fatalf("expected one provider call, got %d", calls.Load())
	}
}
