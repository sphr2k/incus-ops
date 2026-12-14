package reconcile

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
)

// An unauthorized restart only leaves a recovery pending: nothing is stopped
// and the recovery is not even consulted.
func TestUnauthorizedRecoveryOnlyReportsPending(t *testing.T) {
	allowed, forbidden := true, false
	running := func(allowRestart *bool) manifest.InstanceSpec {
		return manifest.InstanceSpec{PowerState: "Running", AllowRestart: allowRestart}
	}
	for _, test := range []struct {
		name       string
		spec       manifest.InstanceSpec
		allowPower bool
		want       activation
	}{
		{"restart forbidden", running(&forbidden), true, activation{}},
		{"restart undeclared", running(nil), true, activation{}},
		{"power not delegated", running(&allowed), false, activation{}},
		{"authorized", running(&allowed), true, activation{recover: true}},
	} {
		t.Run(test.name, func(t *testing.T) {
			recovered := 0
			refresh := &BoundRefresh{
				Pacer:          &StartPacer{},
				Changed:        func(context.Context) ChangedScopes { return ChangedScopes{Recover: true} },
				Consume:        func(context.Context, string) (bool, error) { t.Fatal("recovery claimed a change"); return false, nil },
				LiveApplied:    func(context.Context) error { return nil },
				RecoverStartup: func(context.Context) (time.Time, bool) { recovered++; return time.Time{}, false },
			}
			if got := refresh.plan(t.Context(), test.spec, true, test.allowPower); got != test.want {
				t.Fatalf("plan = %+v, want %+v", got, test.want)
			}
			if recovered != 0 {
				t.Fatalf("plan consulted the recovery %d times", recovered)
			}
		})
	}
}

// Live-scoped material is re-applied and never stands in for a restart.
func TestLiveRecoveryDoesNotRestartWorkload(t *testing.T) {
	allowed := true
	spec := manifest.InstanceSpec{PowerState: "Running", AllowRestart: &allowed}
	refresh := &BoundRefresh{
		Pacer:          &StartPacer{},
		Changed:        func(context.Context) ChangedScopes { return ChangedScopes{Live: true} },
		Consume:        func(context.Context, string) (bool, error) { return false, nil },
		LiveApplied:    func(context.Context) error { return nil },
		RecoverStartup: func(context.Context) (time.Time, bool) { t.Fatal("live recovery consulted a restart"); return time.Time{}, false },
	}
	if got := refresh.plan(t.Context(), spec, true, true); got != (activation{live: true}) {
		t.Fatalf("live recovery plan = %+v, want live activation only", got)
	}
}

// A confirmed startup resets the wait. A dispatched start arms a wait that
// doubles from the startup window, capped at maxStartWait.
func TestStartPacingGrowsAndConfirmationResets(t *testing.T) {
	now := time.Now()
	var pacer StartPacer
	if !pacer.Admit(now) {
		t.Fatal("first start was not admitted")
	}
	var waits []time.Duration
	at := now
	for range 8 {
		pacer.Arm(at)
		next := pacer.notBefore
		waits = append(waits, next.Sub(at))
		at = next
	}
	want := []time.Duration{
		policy.StartupWindow, 2 * policy.StartupWindow, 4 * policy.StartupWindow, 8 * policy.StartupWindow,
		maxStartWait, maxStartWait, maxStartWait, maxStartWait,
	}
	for i := range want {
		if waits[i] != want[i] {
			t.Fatalf("wait %d = %s, want %s (all: %v)", i, waits[i], want[i], waits)
		}
	}
	pacer.Confirm()
	if !pacer.Admit(now) {
		t.Fatal("a confirmed startup did not reset the pacing")
	}
	if got := pacer.ObserveSession(uuid.New(), now); !got.Equal(now) {
		t.Fatalf("first observed session started at %s, want %s", got, now)
	}
	later := now.Add(time.Hour)
	if got := pacer.ObserveSession(uuid.New(), later); !got.Equal(later) {
		t.Fatalf("a new session was dated %s, want %s", got, later)
	}
}

// A 403 at the power endpoint is a definite rejection. It leaves no state
// behind, so the next submission goes through.
func TestPowerStopRejectionAllowsLaterSubmission(t *testing.T) {
	a, daemon, _, rev, _ := testApplier(t)
	ctx := t.Context()
	instance := desiredInstance()
	instance.Spec.PowerState = "Running"
	if err := a.Instance(ctx, instance, rev); err != nil {
		t.Fatal(err)
	}
	daemon.change(func(f *fixture) {
		f.intercept = func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method == http.MethodPut && r.URL.Path == "/1.0/instances/"+name+"/state" {
				replyError(w, http.StatusForbidden)
				return true
			}
			return false
		}
	})
	if err := a.power(ctx, instanceKey, rev, "Stopped", nil); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("stop rejection: %v", err)
	}
	daemon.change(func(f *fixture) { f.intercept = nil })
	if err := a.power(ctx, instanceKey, rev, "Stopped", nil); err != nil {
		t.Fatalf("submission after a rejection: %v", err)
	}
}
