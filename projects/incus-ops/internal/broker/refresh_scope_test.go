//go:build linux || darwin

package broker

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/policy"
)

const (
	scopeRestartFile = "/run/app/restart"
	scopeLiveFile    = "/run/app/live"
)

// A mixed binding reports which activation scope actually changed: a change
// confined to Live files is Live, and any changed Restart scope dominates.
func TestRefreshReportsTheActivationOfTheChangedScope(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		values := map[string]string{"ENV": "env-1", "RESTART": "restart-1", "LIVE": "live-1"}
		resolver := NewResolver(providerFunc(func(_ context.Context, keys []string) (map[string]string, error) {
			out := make(map[string]string, len(keys))
			for _, key := range keys {
				out[key] = values[key]
			}
			return out, nil
		}))
		env, restart, live := policy.Projection{Key: "ENV"}, policy.Projection{Key: "RESTART"}, policy.Projection{Key: "LIVE"}
		b, err := resolver.bindOutputs(bindingA, 42,
			map[string]string{"VALUE": env.Selector()},
			map[string]string{scopeRestartFile: restart.Selector(), scopeLiveFile: live.Selector()},
			map[string]policy.Projection{env.Selector(): env, restart.Selector(): restart, live.Selector(): live})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(b.Revoke)
		b.fileActivations = map[string]string{scopeRestartFile: policy.ActivationRestart, scopeLiveFile: policy.ActivationLive}
		const interval = time.Minute
		b.configureRefresh(interval, uuid.New())

		request := func(path, receipt string) *httptest.ResponseRecorder {
			t.Helper()
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("{}"))
			req.Header.Set(policy.StartupHeader, receipt)
			response := httptest.NewRecorder()
			b.ServeHTTP(response, req)
			return response
		}
		// start performs an authorized workload startup and confirms its baseline.
		start := func() uuid.UUID {
			t.Helper()
			startup := uuid.New()
			if !b.armStartup(b.armedStartup(), startup, time.Now()) {
				t.Fatal("startup could not be armed")
			}
			receipt := request(policy.ResolvePath, "").Header().Get(policy.StartupHeader)
			if request(policy.ConfirmPath, receipt).Code != http.StatusNoContent {
				t.Fatal("startup could not be confirmed")
			}
			return startup
		}
		round := func() policy.RefreshResult {
			t.Helper()
			time.Sleep(interval)
			_, _ = b.refreshRound(time.Now())
			synctest.Wait()
			result, _ := b.refreshRound(time.Now())
			return result
		}
		expect := func(result policy.RefreshResult, state, activation string) {
			t.Helper()
			if result.State != state || result.Activation != activation {
				t.Fatalf("refresh = %s/%q, want %s/%q", result.State, result.Activation, state, activation)
			}
		}

		startup := start()
		expect(round(), policy.RefreshUnchanged, "")

		// Only the Live file changed while Restart env and file are unchanged.
		values["LIVE"] = "live-2"
		change := round()
		expect(change, policy.RefreshChanged, policy.ActivationLive)

		// The claimed Live change is applied by materialization, which must not
		// deliver Restart outputs and must not be reported again afterwards.
		if !b.claimRefresh(startup, change.Event, uuid.New(), time.Now()) {
			t.Fatal("live change could not be claimed")
		}
		applied := request(policy.MaterializePath, "")
		if applied.Code != http.StatusOK || !strings.Contains(applied.Body.String(), "live-2") ||
			strings.Contains(applied.Body.String(), "restart-1") || strings.Contains(applied.Body.String(), "env-1") {
			t.Fatalf("materialization did not deliver exactly the Live scope: %d", applied.Code)
		}
		expect(round(), policy.RefreshUnchanged, "")
		expect(round(), policy.RefreshUnchanged, "")

		// An unclaimed materialization is not application evidence.
		values["LIVE"] = "live-3"
		expect(round(), policy.RefreshChanged, policy.ActivationLive)
		if request(policy.MaterializePath, "").Code != http.StatusOK {
			t.Fatal("materialization failed")
		}
		time.Sleep(policy.StartupWindow)
		expect(round(), policy.RefreshChanged, policy.ActivationLive)

		// A changed Restart scope dominates, alone or together with Live.
		values["RESTART"] = "restart-2"
		time.Sleep(policy.StartupWindow)
		expect(round(), policy.RefreshChanged, policy.ActivationRestart)
		start()
		expect(round(), policy.RefreshUnchanged, "")
		values["ENV"] = "env-2"
		expect(round(), policy.RefreshChanged, policy.ActivationRestart)
	})
}
