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

// A mixed binding reports which activation scopes actually changed, and a
// Live change is settled only once its claim holder confirms the application.
func TestRefreshNamesChangedScopesAndSettlesLiveOnlyOnConfirmedApplication(t *testing.T) {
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
		b.configureRefresh(interval, uuid.New(), false)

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
		expect := func(result policy.RefreshResult, state string, restart, live bool) {
			t.Helper()
			if result.State != state || result.Restart != restart || result.Live != live {
				t.Fatalf("refresh = %s restart=%t live=%t, want %s restart=%t live=%t",
					result.State, result.Restart, result.Live, state, restart, live)
			}
		}
		materialize := func(want string) {
			t.Helper()
			response := request(policy.MaterializePath, "")
			body := response.Body.String()
			if response.Code != http.StatusOK || !strings.Contains(body, want) ||
				strings.Contains(body, values["RESTART"]) || strings.Contains(body, values["ENV"]) {
				t.Fatalf("materialization did not deliver exactly the Live scope: %d", response.Code)
			}
		}

		startup := start()
		expect(round(), policy.RefreshUnchanged, false, false)

		// Only the Live file changed while Restart env and file are unchanged.
		values["LIVE"] = "live-2"
		change := round()
		expect(change, policy.RefreshChanged, false, true)

		// Delivery to the materializer is not application. Without a
		// confirmation, as after a failed write, the change stays due and can
		// be delivered again under the same claim.
		claim := uuid.New()
		if b.claimRefresh(startup, change.Event, claim, true, time.Now()) {
			t.Fatal("an unclaimed change was confirmed as applied")
		}
		if !b.claimRefresh(startup, change.Event, claim, false, time.Now()) {
			t.Fatal("live change could not be claimed")
		}
		if b.claimRefresh(startup, change.Event, claim, true, time.Now()) {
			t.Fatal("a change that was never delivered was confirmed as applied")
		}
		materialize("live-2")
		if still, _ := b.refreshRound(time.Now()); still.State != policy.RefreshChanged || still.Event != change.Event {
			t.Fatal("delivery alone settled the live change")
		}
		materialize("live-2")
		if b.claimRefresh(startup, change.Event, uuid.New(), true, time.Now()) {
			t.Fatal("another claim confirmed the application")
		}
		// Published but not applied: the Live generation is ahead by one.
		generations := func(want policy.RefreshGenerations) {
			t.Helper()
			if got, _ := b.refreshRound(time.Now()); got.Generations != want {
				t.Fatalf("generations = %+v, want %+v", got.Generations, want)
			}
		}
		generations(policy.RefreshGenerations{RestartApplied: 1, RestartPublished: 1, LiveApplied: 1, LivePublished: 2})
		if !b.claimRefresh(startup, change.Event, claim, true, time.Now()) {
			t.Fatal("the claim holder could not confirm the application")
		}
		// Confirmed: the workload has generation 2 of the Live scope.
		expect(round(), policy.RefreshUnchanged, false, false)
		generations(policy.RefreshGenerations{RestartApplied: 1, RestartPublished: 1, LiveApplied: 2, LivePublished: 2})
		expect(round(), policy.RefreshUnchanged, false, false)

		// Materialization without a claim, such as one started by the workload
		// itself, is not application evidence.
		values["LIVE"] = "live-3"
		change = round()
		expect(change, policy.RefreshChanged, false, true)
		materialize("live-3")
		if b.claimRefresh(startup, change.Event, uuid.New(), true, time.Now()) {
			t.Fatal("an unclaimed materialization was confirmed as applied")
		}
		time.Sleep(policy.RefreshFreshWindow)
		change = round()
		expect(change, policy.RefreshChanged, false, true)

		// A Restart scope that also changed is named separately. Applying the
		// Live scope settles only that scope: the restart stays pending as a
		// new change that the Live claim does not cover.
		values["RESTART"] = "restart-2"
		time.Sleep(policy.RefreshFreshWindow)
		change = round()
		expect(change, policy.RefreshChanged, true, true)
		claim = uuid.New()
		if !b.claimRefresh(startup, change.Event, claim, false, time.Now()) {
			t.Fatal("mixed change could not be claimed")
		}
		values["RESTART"] = "restart-1"
		materialize("live-3")
		values["RESTART"] = "restart-2"
		if !b.claimRefresh(startup, change.Event, claim, true, time.Now()) {
			t.Fatal("live part of a mixed change could not be confirmed")
		}
		pending, _ := b.refreshRound(time.Now())
		expect(pending, policy.RefreshChanged, true, false)
		if pending.Event == change.Event || b.claimRefresh(startup, pending.Event, claim, true, time.Now()) {
			t.Fatal("the pending restart is still covered by the live claim")
		}
		// Reading the pending restart also schedules a prompt recheck, without
		// waiting for the interval, so the restart gets current values and
		// fresh evidence under a new event.
		synctest.Wait()
		rechecked, _ := b.refreshRound(time.Now())
		expect(rechecked, policy.RefreshChanged, true, false)
		if rechecked.Event == pending.Event || !rechecked.Fresh(time.Now()) {
			t.Fatalf("pending restart was not rechecked promptly: %+v after %+v", rechecked, pending)
		}

		// A later Live change is still reported while the restart is pending.
		values["LIVE"] = "live-4"
		time.Sleep(policy.RefreshFreshWindow)
		expect(round(), policy.RefreshChanged, true, true)

		// An authorized startup confirms both scopes at their published
		// generations.
		start()
		expect(round(), policy.RefreshUnchanged, false, false)
		settled, _ := b.refreshRound(time.Now())
		if g := settled.Generations; g.RestartApplied != g.RestartPublished || g.LiveApplied != g.LivePublished || g.RestartApplied < 2 || g.LiveApplied < 4 {
			t.Fatalf("startup did not apply the published generations: %+v", g)
		}
		values["ENV"] = "env-2"
		expect(round(), policy.RefreshChanged, true, false)
	})
}

func TestExpiredLiveChangeGetsFreshEvidenceBeforeNextInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		value := "live-1"
		resolver := NewResolver(providerFunc(func(_ context.Context, _ []string) (map[string]string, error) {
			return map[string]string{"LIVE": value}, nil
		}))
		projection := policy.Projection{Key: "LIVE"}
		b, err := resolver.bindOutputs(bindingA, 42, nil,
			map[string]string{scopeLiveFile: projection.Selector()},
			map[string]policy.Projection{projection.Selector(): projection})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(b.Revoke)
		b.fileActivations = map[string]string{scopeLiveFile: policy.ActivationLive}
		const interval = 15 * time.Minute
		b.configureRefresh(interval, uuid.New(), false)

		startup := uuid.New()
		if !b.armStartup(uuid.Nil, startup, time.Now()) {
			t.Fatal("startup could not be armed")
		}
		request := func(path, receipt string) *httptest.ResponseRecorder {
			t.Helper()
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("{}"))
			req.Header.Set(policy.StartupHeader, receipt)
			response := httptest.NewRecorder()
			b.ServeHTTP(response, req)
			return response
		}
		receipt := request(policy.ResolvePath, "").Header().Get(policy.StartupHeader)
		if request(policy.ConfirmPath, receipt).Code != http.StatusNoContent {
			t.Fatal("startup could not be confirmed")
		}

		observe := func() policy.RefreshResult {
			t.Helper()
			_, _ = b.refreshRound(time.Now())
			synctest.Wait()
			result, _ := b.refreshRound(time.Now())
			return result
		}
		value = "live-2"
		time.Sleep(interval)
		published := observe()
		if !published.Live || published.Restart || !published.Fresh(time.Now()) {
			t.Fatalf("first publication: %+v", published)
		}
		// The reconciler missed the initial window, as it can on a remote
		// member. Fresh evidence must not depend on the next 15-minute round.
		time.Sleep(policy.RefreshFreshWindow)
		claim := uuid.New()
		if b.claimRefresh(startup, published.Event, claim, false, time.Now()) {
			t.Fatal("expired publication admitted a claim")
		}
		rechecked := observe()
		if rechecked.Event == published.Event || !rechecked.Fresh(time.Now()) || !rechecked.Live || rechecked.Restart ||
			rechecked.Generations != published.Generations {
			t.Fatalf("recheck = %+v after %+v", rechecked, published)
		}
		if b.claimRefresh(startup, published.Event, claim, false, time.Now()) ||
			!b.claimRefresh(startup, rechecked.Event, claim, false, time.Now()) {
			t.Fatal("only the fresh Live event may be claimed")
		}
		delivery := request(policy.MaterializePath, "")
		if delivery.Code != http.StatusOK || !strings.Contains(delivery.Body.String(), value) {
			t.Fatalf("Live materialization failed: %d", delivery.Code)
		}
		if !b.claimRefresh(startup, rechecked.Event, claim, true, time.Now()) {
			t.Fatal("fresh Live event could not be confirmed")
		}
		confirmed := observe()
		if confirmed.Generations.LiveApplied != 2 || confirmed.Generations.LivePublished != 2 || confirmed.Startup != startup {
			t.Fatalf("confirmation = %+v", confirmed)
		}
	})
}

func TestLiveRecoveryAfterBrokerRestart(t *testing.T) {
	for _, test := range []struct {
		name  string
		mixed bool
	}{{"live only", false}, {"mixed binding", true}} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				liveValue := "fixture-live-before"
				const restartValue = "fixture-restart"
				const interval = time.Minute
				newBinding := func() *Binding {
					t.Helper()
					env := map[string]string{}
					if test.mixed {
						env["VALUE"] = "RESTART"
					}
					b, err := NewResolver(nil).bind(bindingA, 42, env, map[string]string{scopeLiveFile: "LIVE"})
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(b.Revoke)
					b.fileActivations = map[string]string{scopeLiveFile: policy.ActivationLive}
					b.configureRefresh(interval, uuid.New(), false)
					return b
				}
				install := func(b *Binding) {
					t.Helper()
					values := policy.Resolution{Env: map[string]string{}, Files: map[string]string{scopeLiveFile: liveValue}}
					if test.mixed {
						values.Env["VALUE"] = restartValue
					}
					b.mu.Lock()
					defer b.mu.Unlock()
					b.material = &residentMaterial{env: values.Env, files: values.Files, digest: b.scopeDigest(values),
						freshUntil: time.Now().Add(time.Hour)}
				}
				request := func(b *Binding, path, receipt string) *httptest.ResponseRecorder {
					t.Helper()
					req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("{}"))
					req.Header.Set(policy.StartupHeader, receipt)
					response := httptest.NewRecorder()
					b.ServeHTTP(response, req)
					return response
				}
				before := newBinding()
				install(before)
				startup := uuid.New()
				if !before.armStartup(uuid.Nil, startup, time.Now()) {
					t.Fatal("failed to arm initial startup")
				}
				receipt := request(before, policy.ResolvePath, "").Header().Get(policy.StartupHeader)
				if request(before, policy.ConfirmPath, receipt).Code != http.StatusNoContent {
					t.Fatal("failed to confirm initial startup")
				}
				before.Revoke()

				after := newBinding()
				observe := func() policy.RefreshResult {
					t.Helper()
					_, _ = after.refreshRound(time.Now())
					synctest.Wait()
					result, _ := after.refreshRound(time.Now())
					return result
				}
				liveValue = "fixture-live-after"
				install(after)
				time.Sleep(interval)
				first := observe()
				if !first.LiveRecovery() || first.Restart || first.Startup == startup || first.Generations.LiveApplied != 0 {
					t.Fatalf("first recovery publication = %+v", first)
				}
				claim := uuid.New()
				if !after.claimRefresh(first.Startup, first.Event, claim, false, time.Now()) {
					t.Fatal("recovery could not be claimed")
				}
				if after.claimRefresh(first.Startup, first.Event, claim, true, time.Now()) {
					t.Fatal("claim without delivery established a baseline")
				}
				write := func() {
					t.Helper()
					w := request(after, policy.MaterializePath, "")
					if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), liveValue) || strings.Contains(w.Body.String(), restartValue) {
						t.Fatalf("unexpected materializer output: HTTP %d", w.Code)
					}
				}
				write()
				liveValue = "fixture-live-latest"
				install(after)
				if after.claimRefresh(first.Startup, first.Event, claim, true, time.Now()) {
					t.Fatal("superseded resident material settled the old publication")
				}
				current := observe()
				if !current.LiveRecovery() || current.Event == first.Event ||
					!after.claimRefresh(current.Startup, current.Event, claim, false, time.Now()) {
					t.Fatalf("latest recovery publication = %+v", current)
				}
				write()
				if got := observe(); got.Generations.LiveApplied != 0 {
					t.Fatal("delivery alone advanced the applied generation")
				}
				if !after.claimRefresh(current.Startup, current.Event, claim, true, time.Now()) {
					t.Fatal("could not settle current Live application")
				}
				applied := observe()
				time.Sleep(interval)
				next := observe()
				if next.State != policy.RefreshUnchanged || !next.LiveRecovery() ||
					next.Startup != applied.Startup || !next.CheckedAt.Equal(applied.CheckedAt) ||
					next.Generations != applied.Generations || next.Generations.LiveApplied == 0 ||
					next.Generations.RestartApplied != 0 || next.Event != uuid.Nil {
					t.Fatalf("second pass after application = %+v, previous = %+v", next, applied)
				}
				if request(after, policy.ConfirmPath, receipt).Code != http.StatusForbidden {
					t.Fatal("recovered Live evidence admitted a previous session startup receipt")
				}
			})
		})
	}
}

func TestPushedMaterialWinsInFlightProviderResponse(t *testing.T) {
	for _, path := range []string{policy.ResolvePath, policy.MaterializePath} {
		t.Run(path, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fetching, resume := make(chan struct{}), make(chan struct{})
				b, err := NewResolver(providerFunc(func(context.Context, []string) (map[string]string, error) {
					close(fetching)
					<-resume
					return map[string]string{"LIVE": "provider-fixture"}, nil
				})).bind(bindingA, 42, nil, map[string]string{scopeLiveFile: "LIVE"})
				if err != nil {
					t.Fatal(err)
				}
				defer b.Revoke()
				b.fileActivations = map[string]string{scopeLiveFile: policy.ActivationLive}
				b.configureRefresh(time.Minute, uuid.New(), false)
				startup := uuid.New()
				if !b.armStartup(uuid.Nil, startup, time.Now()) {
					t.Fatal("startup could not be armed")
				}

				done := make(chan *httptest.ResponseRecorder, 1)
				go func() { done <- requestMaterialFixture(b, path, "") }()
				<-fetching
				b.mu.Lock()
				values := policy.Resolution{Env: map[string]string{}, Files: map[string]string{scopeLiveFile: "resident-fixture"}}
				b.material = &residentMaterial{env: values.Env, files: values.Files, digest: b.scopeDigest(values),
					freshUntil: time.Now().Add(time.Minute)}
				b.mu.Unlock()
				close(resume)

				response := <-done
				if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "resident-fixture") ||
					strings.Contains(response.Body.String(), "provider-fixture") {
					t.Fatalf("response did not serve resident material: HTTP %d", response.Code)
				}
				if path == policy.ResolvePath {
					receipt := response.Header().Get(policy.StartupHeader)
					if requestMaterialFixture(b, policy.ConfirmPath, receipt).Code != http.StatusNoContent ||
						b.refresh.baseline != b.scopeDigest(values) {
						t.Fatal("startup receipt did not confirm the resident response")
					}
				}
			})
		})
	}
}

func TestOrdinaryLiveAcknowledgmentRejectsSupersededMaterial(t *testing.T) {
	for _, tc := range []struct {
		name, latestValue string
		redeliver         bool
	}{
		{"changed output", "live-c", false},
		{"return to baseline", "live-c", true},
		{"changed certificate evidence", "live-b", false},
		{"redelivery with changed certificate evidence", "live-b", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b, err := NewResolver(nil).bind(bindingA, 42, nil, map[string]string{scopeLiveFile: "LIVE"})
				if err != nil {
					t.Fatal(err)
				}
				defer b.Revoke()
				b.fileActivations = map[string]string{scopeLiveFile: policy.ActivationLive}
				const interval = time.Minute
				b.configureRefresh(interval, uuid.New(), false)
				install := func(value, certificate string) {
					b.mu.Lock()
					defer b.mu.Unlock()
					values := policy.Resolution{Env: map[string]string{}, Files: map[string]string{scopeLiveFile: value}}
					b.material = &residentMaterial{env: values.Env, files: values.Files, digest: b.scopeDigest(values),
						freshUntil:   time.Now().Add(time.Hour),
						certificates: policy.CertificateGenerations{Live: map[string]string{"fixture": certificate}}}
				}
				observe := func() policy.RefreshResult {
					_, _ = b.refreshRound(time.Now())
					synctest.Wait()
					result, _ := b.refreshRound(time.Now())
					return result
				}
				install("live-a", "cert-a")
				startup := uuid.New()
				if !b.armStartup(uuid.Nil, startup, time.Now()) {
					t.Fatal("startup could not be armed")
				}
				receipt := requestMaterialFixture(b, policy.ResolvePath, "").Header().Get(policy.StartupHeader)
				if requestMaterialFixture(b, policy.ConfirmPath, receipt).Code != http.StatusNoContent {
					t.Fatal("startup could not be confirmed")
				}

				install("live-b", "cert-b")
				time.Sleep(interval)
				previous := observe()
				claim := uuid.New()
				if !previous.Live || previous.LiveRecovery() || !b.claimRefresh(startup, previous.Event, claim, false, time.Now()) {
					t.Fatal("ordinary Live change could not be claimed")
				}
				if requestMaterialFixture(b, policy.MaterializePath, "").Code != http.StatusOK {
					t.Fatal("initial Live materialization failed")
				}
				install(tc.latestValue, "cert-c")
				if tc.redeliver && requestMaterialFixture(b, policy.MaterializePath, "").Code != http.StatusOK {
					t.Fatal("Live redelivery failed")
				}
				if b.claimRefresh(startup, previous.Event, claim, true, time.Now()) {
					t.Fatal("superseded Live delivery was acknowledged")
				}
				wantCertificate := "cert-c"
				if tc.name == "return to baseline" {
					// C may already be on disk. A matching the old receipt
					// cannot establish what is installed now.
					wantCertificate = "cert-a"
					install("live-a", wantCertificate)
				}
				current := observe()
				currentClaim := uuid.New()
				if !current.Live || current.Event == previous.Event ||
					current.AppliedCertificates.Live["fixture"] != "cert-a" ||
					!b.claimRefresh(startup, current.Event, currentClaim, false, time.Now()) {
					t.Fatalf("latest Live change could not be claimed: %+v", current)
				}
				if requestMaterialFixture(b, policy.MaterializePath, "").Code != http.StatusOK {
					t.Fatal("latest Live materialization failed")
				}
				if b.claimRefresh(startup, previous.Event, claim, true, time.Now()) ||
					!b.claimRefresh(startup, current.Event, currentClaim, true, time.Now()) {
					t.Fatal("only the current claim should acknowledge the latest delivery")
				}
				if got := observe(); got.State != policy.RefreshUnchanged || got.AppliedCertificates.Live["fixture"] != wantCertificate {
					t.Fatalf("latest Live evidence was not applied: %+v", got)
				}
			})
		})
	}
}

func requestMaterialFixture(b *Binding, path, receipt string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("{}"))
	req.Header.Set(policy.StartupHeader, receipt)
	response := httptest.NewRecorder()
	b.ServeHTTP(response, req)
	return response
}
