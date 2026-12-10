package engine

import (
	"strings"
	"testing"
	"time"

	"github.com/cosi-project/runtime/pkg/resource/typed"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/deploymentstatus"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/policy"
)

// Delivery status comes from what the workload confirmed, not from readiness:
// applied names the startup or confirmed Live update the workload has, and
// published names a newer change it does not have yet.
func TestConfigurationDeliveryReportsAppliedAndPublishedPerScope(t *testing.T) {
	startup, event, liveUpdate := uuid.New(), uuid.New(), uuid.New()
	checked := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	both := declaredScopes{restart: true, live: true}
	scope := func(state, reason, applied, published string) deploymentstatus.ScopeDelivery {
		return deploymentstatus.ScopeDelivery{State: state, Reason: reason, Applied: applied, Published: published}
	}
	applied := scope(deploymentstatus.ScopeApplied, "configuration_applied", startup.String(), "")
	for _, test := range []struct {
		name          string
		result        policy.RefreshResult
		declared      declaredScopes
		authorized    bool
		restart, live deploymentstatus.ScopeDelivery
	}{
		{"startup not confirmed", policy.RefreshResult{State: policy.RefreshUnconfirmed}, both, true,
			scope(deploymentstatus.ScopeUnconfirmed, policy.RefreshUnconfirmed, "", ""),
			scope(deploymentstatus.ScopeUnconfirmed, policy.RefreshUnconfirmed, "", "")},
		{"no report for the binding", policy.RefreshResult{}, both, true,
			scope(deploymentstatus.ScopeUnconfirmed, "configuration_unreported", "", ""),
			scope(deploymentstatus.ScopeUnconfirmed, "configuration_unreported", "", "")},
		{"unchanged since startup", policy.RefreshResult{State: policy.RefreshUnchanged, Startup: startup, CheckedAt: checked}, both, true,
			applied, applied},
		{"live update confirmed after startup", policy.RefreshResult{State: policy.RefreshUnchanged, Startup: startup, LiveApplied: liveUpdate, CheckedAt: checked}, both, true,
			applied, scope(deploymentstatus.ScopeApplied, "configuration_applied", liveUpdate.String(), "")},
		{"provider unavailable keeps what is applied", policy.RefreshResult{State: policy.RefreshUnavailable, Startup: startup, CheckedAt: checked}, both, true,
			scope(deploymentstatus.ScopeUnavailable, policy.RefreshUnavailable, startup.String(), ""),
			scope(deploymentstatus.ScopeUnavailable, policy.RefreshUnavailable, startup.String(), "")},
		{"live scope published", policy.RefreshResult{State: policy.RefreshChanged, Live: true, Startup: startup, Event: event, CheckedAt: checked}, both, false,
			applied, scope(deploymentstatus.ScopePublished, "live_update_due", startup.String(), event.String())},
		{"restart scope published, restart authorized", policy.RefreshResult{State: policy.RefreshChanged, Restart: true, Startup: startup, Event: event, CheckedAt: checked}, both, true,
			scope(deploymentstatus.ScopePublished, "restart_due", startup.String(), event.String()), applied},
		{"restart scope published, restart not authorized", policy.RefreshResult{State: policy.RefreshChanged, Restart: true, Startup: startup, Event: event, CheckedAt: checked}, both, false,
			scope(deploymentstatus.ScopeRestartPending, "configuration_restart_pending", startup.String(), event.String()), applied},
		{"both published, restart not authorized", policy.RefreshResult{State: policy.RefreshChanged, Restart: true, Live: true, Startup: startup, LiveApplied: liveUpdate, Event: event, CheckedAt: checked}, both, false,
			scope(deploymentstatus.ScopeRestartPending, "configuration_restart_pending", startup.String(), event.String()),
			scope(deploymentstatus.ScopePublished, "live_update_due", liveUpdate.String(), event.String())},
		{"only restart scope declared", policy.RefreshResult{State: policy.RefreshUnchanged, Startup: startup, CheckedAt: checked}, declaredScopes{restart: true}, true,
			applied, scope(deploymentstatus.ScopeNotDeclared, "scope_not_declared", "", "")},
		{"only live scope declared", policy.RefreshResult{State: policy.RefreshChanged, Live: true, Startup: startup, Event: event, CheckedAt: checked}, declaredScopes{live: true}, false,
			scope(deploymentstatus.ScopeNotDeclared, "scope_not_declared", "", ""),
			scope(deploymentstatus.ScopePublished, "live_update_due", startup.String(), event.String())},
	} {
		got := configurationDelivery(test.result, test.declared, test.authorized)
		if got.Restart != test.restart || got.Live != test.live || !got.CheckedAt.Equal(test.result.CheckedAt) {
			t.Errorf("%s:\n got restart=%+v live=%+v\nwant restart=%+v live=%+v", test.name, got.Restart, got.Live, test.restart, test.live)
		}
	}
}

func TestDeclaredScopesFollowBindingOutputs(t *testing.T) {
	for _, test := range []struct {
		name  string
		grant policy.Binding
		want  declaredScopes
	}{
		{"env only", policy.Binding{Env: map[string]string{"A": "a"}}, declaredScopes{restart: true}},
		{"live file only", policy.Binding{Files: map[string]string{"/l": "a"}, FileActivations: map[string]string{"/l": policy.ActivationLive}}, declaredScopes{live: true}},
		{"file without declared activation is Restart", policy.Binding{Files: map[string]string{"/r": "a"}}, declaredScopes{restart: true}},
		{"mixed", policy.Binding{Env: map[string]string{"A": "a"}, Files: map[string]string{"/l": "a"}, FileActivations: map[string]string{"/l": policy.ActivationLive}}, declaredScopes{restart: true, live: true}},
		{"nothing", policy.Binding{}, declaredScopes{}},
	} {
		if got := scopesOf(test.grant); got != test.want {
			t.Errorf("%s: %+v, want %+v", test.name, got, test.want)
		}
	}
}

// The publisher takes delivery evidence only from the action of the active
// revision; an action recorded for another revision carries none.
func TestPublisherTakesDeliveryEvidenceOnlyFromTheActiveRevision(t *testing.T) {
	ctx := t.Context()
	st := state.WrapCore(inmem.NewState())
	rev := journal.Revision{Commit: strings.Repeat("a", 40), Generation: 2}
	delivery := &deploymentstatus.ConfigurationDelivery{
		Restart: deploymentstatus.ScopeDelivery{State: deploymentstatus.ScopeRestartPending, Reason: configurationRestartPending},
	}
	const id = "Instance/example//app"
	recorded := typed.NewResource[actionStatus, statusExtension](metadata(statusType, id),
		actionStatus{Revision: rev, Ready: true, Reason: configurationRestartPending, Configuration: delivery})
	if err := st.Create(ctx, recorded); err != nil {
		t.Fatal(err)
	}
	publisher := &statusPublisher{runtime: &Runtime{st: st}}
	if action := publisher.action(ctx, id, rev); action.Configuration == nil || action.Configuration.Restart != delivery.Restart {
		t.Fatalf("delivery evidence of the active revision was dropped: %+v", action.Configuration)
	}
	older := journal.Revision{Commit: strings.Repeat("b", 40), Generation: 1}
	if action := publisher.action(ctx, id, older); action.Configuration != nil || action.Reason != "action_stale" {
		t.Fatalf("delivery evidence leaked from another revision: %+v", action)
	}
}
