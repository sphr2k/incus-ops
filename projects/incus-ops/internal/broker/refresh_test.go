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

func TestRefreshRequiresConfirmedStartupAndUsesAuthorizedValues(t *testing.T) {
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

		// Once the owner has consumed this event and armed a new startup, the
		// already verified values can be transferred without a second fetch.
		if !b.claimRefresh(startup, change.Event, uuid.New(), false, time.Now()) || !b.armStartup(startup, uuid.New(), time.Now()) {
			t.Fatal("fresh output did not authorize the next startup")
		}
		failure = errors.New("synthetic outage after the verified change")
		before := calls
		start := request(policy.ResolvePath, "")
		if start.Code != http.StatusOK || !strings.Contains(start.Body.String(), "rotated") ||
			strings.Contains(start.Body.String(), unused) || before != calls {
			t.Fatal("restart did not receive exactly the previously verified outputs")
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
		if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "rotated") || calls != before {
			t.Fatal("claimed candidate not reused")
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
