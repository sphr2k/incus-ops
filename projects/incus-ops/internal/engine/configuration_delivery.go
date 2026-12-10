package engine

import (
	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/deploymentstatus"
	"github.com/sphr2k/incus-ops/internal/policy"
)

// declaredScopes says which activation scopes a binding has outputs in.
type declaredScopes struct {
	restart, live bool
}

func scopesOf(grant policy.Binding) declaredScopes {
	scopes := declaredScopes{restart: len(grant.Env) > 0}
	for target := range grant.Files {
		if grant.FileActivations[target] == policy.ActivationLive {
			scopes.live = true
		} else {
			scopes.restart = true
		}
	}
	return scopes
}

// configurationDelivery turns the broker's refresh evidence for one binding
// into what the workload has applied and what is published beyond that. It
// infers nothing from policy acknowledgement or material readiness: applied
// means the workload confirmed a startup or the reconciler confirmed a Live
// update.
func configurationDelivery(result policy.RefreshResult, declared declaredScopes, restartAuthorized bool) deploymentstatus.ConfigurationDelivery {
	id := func(value uuid.UUID) string {
		if value == uuid.Nil {
			return ""
		}
		return value.String()
	}
	restart := deploymentstatus.ScopeDelivery{Applied: id(result.Startup)}
	live := deploymentstatus.ScopeDelivery{Applied: id(result.Startup)}
	if result.LiveApplied != uuid.Nil {
		live.Applied = id(result.LiveApplied)
	}
	both := func(state, reason string) {
		restart.State, restart.Reason = state, reason
		live.State, live.Reason = state, reason
	}
	switch result.State {
	case policy.RefreshUnchanged:
		both(deploymentstatus.ScopeApplied, "configuration_applied")
	case policy.RefreshUnavailable:
		both(deploymentstatus.ScopeUnavailable, policy.RefreshUnavailable)
	case policy.RefreshChanged:
		both(deploymentstatus.ScopeApplied, "configuration_applied")
		if result.Restart {
			restart.State, restart.Reason, restart.Published = deploymentstatus.ScopePublished, "restart_due", id(result.Event)
			if !restartAuthorized {
				restart.State, restart.Reason = deploymentstatus.ScopeRestartPending, configurationRestartPending
			}
		}
		if result.Live {
			live.State, live.Reason, live.Published = deploymentstatus.ScopePublished, "live_update_due", id(result.Event)
		}
	default:
		reason := result.State
		if reason == "" {
			reason = "configuration_unreported"
		}
		restart = deploymentstatus.ScopeDelivery{State: deploymentstatus.ScopeUnconfirmed, Reason: reason}
		live = restart
	}
	undeclared := deploymentstatus.ScopeDelivery{State: deploymentstatus.ScopeNotDeclared, Reason: "scope_not_declared"}
	if !declared.restart {
		restart = undeclared
	}
	if !declared.live {
		live = undeclared
	}
	return deploymentstatus.ConfigurationDelivery{Restart: restart, Live: live, CheckedAt: result.CheckedAt}
}
