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
// the applied generation is what the workload confirmed, and the published
// generation exceeds it while an activation is outstanding.
func TestConfigurationDeliveryReportsAppliedAndPublishedPerScope(t *testing.T) {
	startup, event := uuid.New(), uuid.New()
	checked := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	both := declaredScopes{restart: true, live: true}
	scope := func(state, reason string, applied, published uint64) deploymentstatus.ScopeDelivery {
		return deploymentstatus.ScopeDelivery{State: state, Reason: reason, AppliedGeneration: applied, PublishedGeneration: published}
	}
	// Restart scope at generation 3, Live scope at generation 5.
	settled := policy.RefreshGenerations{RestartApplied: 3, RestartPublished: 3, LiveApplied: 5, LivePublished: 5}
	result := func(state string, generations policy.RefreshGenerations, restart, live bool) policy.RefreshResult {
		r := policy.RefreshResult{State: state, Startup: startup, Generations: generations, Restart: restart, Live: live, CheckedAt: checked}
		if state == policy.RefreshChanged {
			r.Event = event
		}
		return r
	}
	newer := func(restart, live uint64) policy.RefreshGenerations {
		return policy.RefreshGenerations{RestartApplied: 3, RestartPublished: 3 + restart, LiveApplied: 5, LivePublished: 5 + live}
	}
	for _, test := range []struct {
		name          string
		result        policy.RefreshResult
		declared      declaredScopes
		authorized    bool
		restart, live deploymentstatus.ScopeDelivery
	}{
		{"startup not confirmed", policy.RefreshResult{State: policy.RefreshUnconfirmed}, both, true,
			scope(deploymentstatus.ScopeUnconfirmed, policy.RefreshUnconfirmed, 0, 0),
			scope(deploymentstatus.ScopeUnconfirmed, policy.RefreshUnconfirmed, 0, 0)},
		{"no report for the binding", policy.RefreshResult{}, both, true,
			scope(deploymentstatus.ScopeUnconfirmed, "configuration_unreported", 0, 0),
			scope(deploymentstatus.ScopeUnconfirmed, "configuration_unreported", 0, 0)},
		{"Live materialization with Restart unconfirmed", result(policy.RefreshUnchanged,
			policy.RefreshGenerations{LiveApplied: 1, LivePublished: 1}, false, false), both, false,
			scope(deploymentstatus.ScopeUnconfirmed, policy.RefreshUnconfirmed, 0, 0),
			scope(deploymentstatus.ScopeApplied, "configuration_applied", 1, 1)},
		{"nothing newer published", result(policy.RefreshUnchanged, settled, false, false), both, true,
			scope(deploymentstatus.ScopeApplied, "configuration_applied", 3, 3),
			scope(deploymentstatus.ScopeApplied, "configuration_applied", 5, 5)},
		{"provider unavailable keeps what is applied", result(policy.RefreshUnavailable, settled, false, false), both, true,
			scope(deploymentstatus.ScopeUnavailable, policy.RefreshUnavailable, 3, 3),
			scope(deploymentstatus.ScopeUnavailable, policy.RefreshUnavailable, 5, 5)},
		{"live scope published", result(policy.RefreshChanged, newer(0, 1), false, true), both, false,
			scope(deploymentstatus.ScopeApplied, "configuration_applied", 3, 3),
			scope(deploymentstatus.ScopePublished, "live_update_due", 5, 6)},
		{"restart scope published, restart authorized", result(policy.RefreshChanged, newer(2, 0), true, false), both, true,
			scope(deploymentstatus.ScopePublished, "restart_due", 3, 5),
			scope(deploymentstatus.ScopeApplied, "configuration_applied", 5, 5)},
		{"restart scope published, restart not authorized", result(policy.RefreshChanged, newer(1, 0), true, false), both, false,
			scope(deploymentstatus.ScopeRestartPending, "configuration_restart_pending", 3, 4),
			scope(deploymentstatus.ScopeApplied, "configuration_applied", 5, 5)},
		{"both published, restart not authorized", result(policy.RefreshChanged, newer(1, 1), true, true), both, false,
			scope(deploymentstatus.ScopeRestartPending, "configuration_restart_pending", 3, 4),
			scope(deploymentstatus.ScopePublished, "live_update_due", 5, 6)},
		{"broker without generation counters", result(policy.RefreshChanged, policy.RefreshGenerations{}, true, false), both, false,
			scope(deploymentstatus.ScopeRestartPending, "configuration_restart_pending", 0, 0),
			scope(deploymentstatus.ScopeApplied, "configuration_applied", 0, 0)},
		{"only restart scope declared", result(policy.RefreshUnchanged, settled, false, false), declaredScopes{restart: true}, true,
			scope(deploymentstatus.ScopeApplied, "configuration_applied", 3, 3),
			scope(deploymentstatus.ScopeNotDeclared, "scope_not_declared", 0, 0)},
		{"only live scope declared", result(policy.RefreshChanged, newer(0, 1), false, true), declaredScopes{live: true}, false,
			scope(deploymentstatus.ScopeNotDeclared, "scope_not_declared", 0, 0),
			scope(deploymentstatus.ScopePublished, "live_update_due", 5, 6)},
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
