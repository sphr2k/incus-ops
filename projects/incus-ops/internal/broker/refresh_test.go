package broker

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/policy"
)

func TestRefreshRequiresConfirmedStartupAndUsesCurrentValues(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		value, unused := "initial", "other-output"
		var failure error
		resolver := NewResolver(providerFunc(func(_ context.Context, keys []string) (map[string]string, error) {
			calls++
			if len(keys) != 1 || keys[0] != "SELECTED" {
				t.Error("refresh read escaped the binding")
			}
			return map[string]string{"SELECTED": value, "OTHER": unused}, failure
		}))
		b := bind(t, resolver, bindingA, map[string]string{"VALUE": "SELECTED"})
		session := uuid.New()
		const interval = time.Minute
		b.configureRefresh(interval, session, false)

		request := func(path, receipt string) *httptest.ResponseRecorder {
			t.Helper()
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("{}"))
			req.Header.Set(policy.StartupHeader, receipt)
			response := httptest.NewRecorder()
			b.ServeHTTP(response, req)
			return response
		}
		check := func(want string) policy.RefreshResult {
			t.Helper()
			result, enabled := b.refreshRound(time.Now())
			if !enabled || result.State != want {
				t.Fatalf("unexpected refresh state: %s", result.State)
			}
			return result
		}
		run := func(want string) policy.RefreshResult {
			t.Helper()
			time.Sleep(interval)
			_, _ = b.refreshRound(time.Now())
			synctest.Wait()
			return check(want)
		}
		if result := request(policy.ResolvePath, ""); result.Code != http.StatusOK || result.Header().Get(policy.StartupHeader) != "" {
			t.Fatal("ordinary workload reads must not arm a baseline")
		}
		check(policy.RefreshUnconfirmed)
		b.refresh.intent = policy.StartupIntent{Session: uuid.New(), ID: uuid.New(), IssuedAt: time.Now()}
		if receipt := request(policy.ResolvePath, "").Header().Get(policy.StartupHeader); receipt != "" {
			t.Fatal("startup from an old broker session armed a baseline")
		}

		startup := uuid.New()
		if !b.armStartup(b.refresh.intent.ID, startup, time.Now()) {
			t.Fatal("startup could not be armed")
		}
		receipt := request(policy.ResolvePath, "").Header().Get(policy.StartupHeader)
		if receipt == "" || request(policy.ConfirmPath, uuid.NewString()).Code != http.StatusForbidden {
			t.Fatal("startup confirmation accepted an unknown receipt")
		}
		check(policy.RefreshUnconfirmed)
		if request(policy.ConfirmPath, receipt).Code != http.StatusNoContent || request(policy.ConfirmPath, receipt).Code != http.StatusForbidden {
			t.Fatal("the correct startup receipt must be accepted exactly once")
		}

		unused = "unused-change"
		run(policy.RefreshUnchanged)
		failure = errors.New("synthetic outage")
		run(policy.RefreshUnavailable)
		failure = nil
		value = "rotated"
		change := run(policy.RefreshChanged)
		if change.Startup != startup || change.Event == uuid.Nil || !change.Fresh(time.Now()) {
			t.Fatal("changed output did not produce fresh restart evidence")
		}

		// A claim for B authorizes a restart, but startup must resolve C if
		// the material has rotated again before delivery.
		if !b.claimRefresh(startup, change.Event, uuid.New(), false, time.Now()) || !b.armStartup(startup, uuid.New(), time.Now()) {
			t.Fatal("fresh output did not authorize the next startup")
		}
		value = "latest"
		before := calls
		start := request(policy.ResolvePath, "")
		if start.Code != http.StatusOK || !strings.Contains(start.Body.String(), "latest") ||
			strings.Contains(start.Body.String(), "rotated") || strings.Contains(start.Body.String(), unused) || before+1 != calls {
			t.Fatal("restart did not receive exactly the current outputs")
		}
		if request(policy.ConfirmPath, start.Header().Get(policy.StartupHeader)).Code != http.StatusNoContent {
			t.Fatal("restart could not confirm a new baseline")
		}
		check(policy.RefreshUnchanged)
	})
}

func TestRPCRefreshClaimAndStartupCAS(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		value := "initial"
		calls := 0
		var failure error
		resolver := NewResolver(providerFunc(func(context.Context, []string) (map[string]string, error) {
			calls++
			return map[string]string{"SELECTED": value}, failure
		}))
		b := bind(t, resolver, bindingA, map[string]string{"VALUE": "SELECTED"})
		b.configureRefresh(time.Minute, uuid.New(), false)
		request := func(path, receipt string) *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("{}"))
			req.Header.Set(policy.StartupHeader, receipt)
			response := httptest.NewRecorder()
			b.ServeHTTP(response, req)
			return response
		}
		startup := uuid.New()
		if !b.armStartup(uuid.Nil, startup, time.Now()) {
			t.Fatal("arm failed")
		}
		response := request(policy.ResolvePath, "")
		if request(policy.ConfirmPath, response.Header().Get(policy.StartupHeader)).Code != http.StatusNoContent {
			t.Fatal("confirm failed")
		}
		value = "rotated"
		time.Sleep(time.Minute)
		_, _ = b.refreshRound(time.Now())
		synctest.Wait()
		change, _ := b.refreshRound(time.Now())
		if change.State != policy.RefreshChanged {
			t.Fatalf("unexpected state: %s", change.State)
		}
		claim := uuid.New()
		if !b.claimRefresh(startup, change.Event, claim, false, time.Now()) {
			t.Fatal("initial claim rejected")
		}
		if !b.claimRefresh(startup, change.Event, claim, false, time.Now()) {
			t.Fatal("claim retry rejected")
		}
		if b.claimRefresh(startup, change.Event, uuid.New(), false, time.Now()) {
			t.Fatal("conflicting claim accepted")
		}
		next := uuid.New()
		if !b.armStartup(startup, next, time.Now()) || b.armStartup(startup, uuid.New(), time.Now()) {
			t.Fatal("startup CAS failed")
		}
		failure = errors.New("synthetic outage")
		before := calls
		response = request(policy.ResolvePath, "")
		if response.Code != http.StatusServiceUnavailable || strings.Contains(response.Body.String(), "rotated") || calls != before+1 {
			t.Fatal("startup reused an old payload during an outage")
		}
	})
}

func TestCertificateEvidenceFollowsAcknowledgedOutputs(t *testing.T) {
	b := bind(t, NewResolver(nil), bindingA, map[string]string{"VALUE": "SELECTED"})
	session := uuid.New()
	b.configureRefresh(0, session, true)
	f := b.refresh
	startup := uuid.New()
	if !b.armStartup(uuid.Nil, startup, time.Now()) {
		t.Fatal("could not arm startup")
	}
	certificates := policy.CertificateGenerations{
		Restart: map[string]string{"gateway": "cert-first"},
		Live:    map[string]string{"gateway": "cert-first"},
	}
	b.refresh.pending = b.startupReceipt(policy.Resolution{Certificates: certificates})
	if b.refresh.pending == nil {
		t.Fatal("could not record the startup response")
	}
	certificates.Restart["gateway"] = "cert-second"
	certificates.Live["gateway"] = "cert-second"

	req := httptest.NewRequest(http.MethodPost, policy.ConfirmPath, strings.NewReader("{}"))
	req.Header.Set(policy.StartupHeader, f.pending.receipt.String())
	response := httptest.NewRecorder()
	b.ServeHTTP(response, req)
	started := f.reported()
	if response.Code != http.StatusNoContent || started.AppliedCertificates.Restart["gateway"] != "cert-first" ||
		started.AppliedCertificates.Live["gateway"] != "cert-first" || started.StartupConfirmedAt.IsZero() {
		t.Fatalf("startup did not confirm the response generation: %d, %+v", response.Code, started)
	}

	event := uuid.New()
	now := time.Now()
	f.intent.Consumed = event
	f.result = policy.RefreshResult{Startup: startup, Event: event, State: policy.RefreshChanged, Live: true, CheckedAt: now}
	b.liveDelivered(policy.Resolution{Certificates: certificates}, now)
	certificates.Live["gateway"] = "cert-third"
	if f.liveApplied(uuid.New(), now) || f.reported().AppliedCertificates.Live["gateway"] != "cert-first" {
		t.Fatal("delivery or a mismatched receipt advanced the applied generation")
	}
	if !f.liveApplied(event, now) {
		t.Fatal("could not confirm the delivered Live generation")
	}
	reported := f.reported()
	applied := reported.AppliedCertificates
	if applied.Restart["gateway"] != "cert-first" || applied.Live["gateway"] != "cert-second" ||
		!reported.StartupConfirmedAt.Equal(started.StartupConfirmedAt) {
		t.Fatalf("Live confirmation changed the wrong scope or generation: %+v", applied)
	}
}

func TestFailedStartupWithdrawsOnlyTheCurrentPreparation(t *testing.T) {
	resolver := NewResolver(providerFunc(func(_ context.Context, _ []string) (map[string]string, error) {
		return map[string]string{"SELECTED": "fixture-value"}, nil
	}))
	b := bind(t, resolver, bindingA, map[string]string{"VALUE": "SELECTED"})
	b.configureRefresh(time.Minute, uuid.New(), false)
	request := func(path, receipt string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("{}"))
		req.Header.Set(policy.StartupHeader, receipt)
		response := httptest.NewRecorder()
		b.ServeHTTP(response, req)
		return response
	}
	prepare := func() string {
		t.Helper()
		if !b.armStartup(b.armedStartup(), uuid.New(), time.Now()) {
			t.Fatal("could not arm startup")
		}
		receipt := request(policy.ResolvePath, "").Header().Get(policy.StartupHeader)
		if receipt == "" || request(policy.ConfirmPath, receipt).Code != http.StatusNoContent {
			t.Fatal("could not report preparation")
		}
		return receipt
	}
	failed := prepare()
	if request(policy.StartupFailedPath, failed).Code != http.StatusNoContent {
		t.Fatal("final exec failure could not withdraw preparation")
	}
	if got, _ := b.refreshRound(time.Now()); got.State != policy.RefreshUnconfirmed || !got.StartupConfirmedAt.IsZero() {
		t.Fatalf("failed startup still had preparation evidence: %+v", got)
	}
	prepare()
	if request(policy.StartupFailedPath, failed).Code != http.StatusForbidden {
		t.Fatal("stale failure withdrew the new run's evidence")
	}
	if got, _ := b.refreshRound(time.Now()); got.State != policy.RefreshUnchanged || got.StartupConfirmedAt.IsZero() {
		t.Fatalf("the current startup lost its preparation evidence: %+v", got)
	}
}

func TestBrokerRestartObservesMaterialWithoutReusingOldStartupReceipt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		value := "fixture-first"
		resolver := NewResolver(providerFunc(func(_ context.Context, _ []string) (map[string]string, error) {
			return map[string]string{"SELECTED": value}, nil
		}))
		const interval = time.Minute
		newBinding := func() *Binding {
			t.Helper()
			b := bind(t, resolver, bindingA, map[string]string{"VALUE": "SELECTED"})
			b.configureRefresh(interval, uuid.New(), false)
			return b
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
		if !before.armStartup(uuid.Nil, uuid.New(), time.Now()) {
			t.Fatal("could not arm initial start")
		}
		lost := request(before, policy.ResolvePath, "").Header().Get(policy.StartupHeader)
		if lost == "" {
			t.Fatal("initial startup did not get a receipt")
		}
		before.Revoke()
		after := newBinding()
		if request(after, policy.ConfirmPath, lost).Code != http.StatusForbidden {
			t.Fatal("replacement broker reused a previous session's receipt")
		}
		for _, next := range []string{"fixture-second", "fixture-third"} {
			value = next
			time.Sleep(interval)
			_, _ = after.refreshRound(time.Now())
			synctest.Wait()
			got, _ := after.refreshRound(time.Now())
			if got.State != policy.RefreshUnconfirmed || !got.CheckedAt.Equal(time.Now()) || got.Startup != uuid.Nil ||
				got.Generations != (policy.RefreshGenerations{}) {
				t.Fatalf("unproven activation stopped observation or reported application: %+v", got)
			}
		}
		if !after.armStartup(uuid.Nil, uuid.New(), time.Now()) {
			t.Fatal("could not arm recovery in the current session")
		}
		latest := request(after, policy.ResolvePath, "")
		if latest.Code != http.StatusOK || !strings.Contains(latest.Body.String(), "fixture-third") ||
			strings.Contains(latest.Body.String(), "fixture-second") {
			t.Fatal("recovery did not get the currently observed material")
		}
	})
}

func TestRefreshClaimRejectsSupersededPushedMaterial(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := bind(t, NewResolver(nil), bindingA, map[string]string{"VALUE": "SELECTED"})
		const interval = time.Minute
		b.configureRefresh(interval, uuid.New(), false)
		install := func(value string) {
			t.Helper()
			resolution := policy.Resolution{Env: map[string]string{"VALUE": value}}
			b.mu.Lock()
			defer b.mu.Unlock()
			b.material = &residentMaterial{env: resolution.Env, freshUntil: time.Now().Add(time.Hour), digest: b.scopeDigest(resolution)}
		}
		now := time.Now()
		startup := uuid.New()
		if !b.armStartup(uuid.Nil, startup, now) {
			t.Fatal("could not arm startup")
		}
		install("fixture-A")
		start := httptest.NewRecorder()
		b.ServeHTTP(start, httptest.NewRequest(http.MethodPost, policy.ResolvePath, strings.NewReader("{}")))
		confirm := httptest.NewRequest(http.MethodPost, policy.ConfirmPath, strings.NewReader("{}"))
		confirm.Header.Set(policy.StartupHeader, start.Header().Get(policy.StartupHeader))
		confirmed := httptest.NewRecorder()
		b.ServeHTTP(confirmed, confirm)
		if confirmed.Code != http.StatusNoContent {
			t.Fatal("could not report preparation")
		}
		install("fixture-B")
		time.Sleep(interval)
		_, _ = b.refreshRound(time.Now())
		synctest.Wait()
		bVersion, _ := b.refreshRound(time.Now())
		install("fixture-C")
		if !bVersion.Restart || b.claimRefresh(startup, bVersion.Event, uuid.New(), false, time.Now()) {
			t.Fatal("a superseded event authorized a restart")
		}
		_, _ = b.refreshRound(time.Now())
		synctest.Wait()
		cVersion, _ := b.refreshRound(time.Now())
		if !cVersion.Restart || cVersion.Event == bVersion.Event ||
			!b.claimRefresh(startup, cVersion.Event, uuid.New(), false, time.Now()) {
			t.Fatal("the current publication could not authorize a restart")
		}
	})
}
