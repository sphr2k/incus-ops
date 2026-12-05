package broker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/policy"
)

func TestRefreshRequiresConfirmedStartupAndUsesAuthorizedValues(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root, err := os.OpenRoot(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = root.Close() }()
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
		b.configureRefresh(interval, session, root)

		writeIntent := func(session, event uuid.UUID) uuid.UUID {
			t.Helper()
			intent := policy.StartupIntent{Session: session, ID: uuid.New(), IssuedAt: time.Now(), Consumed: event}
			raw, err := json.Marshal(intent)
			if err != nil || policy.WriteFile(root, policy.StartupFile(bindingA), raw, 0o644) != nil {
				t.Fatal("could not write fixture startup authorization")
			}
			return intent.ID
		}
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
		writeIntent(uuid.New(), uuid.Nil)
		if receipt := request(policy.ResolvePath, "").Header().Get(policy.StartupHeader); receipt != "" {
			t.Fatal("startup from an old broker session armed a baseline")
		}

		startup := writeIntent(session, uuid.Nil)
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
		writeIntent(session, change.Event)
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
