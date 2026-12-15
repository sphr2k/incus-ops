package engine

import (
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
	generations := result.Generations
	restart := deploymentstatus.ScopeDelivery{AppliedGeneration: generations.RestartApplied, PublishedGeneration: generations.RestartPublished}
	live := deploymentstatus.ScopeDelivery{AppliedGeneration: generations.LiveApplied, PublishedGeneration: generations.LivePublished}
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
			restart.State, restart.Reason = deploymentstatus.ScopePublished, "restart_due"
			if !restartAuthorized {
				restart.State, restart.Reason = deploymentstatus.ScopeRestartPending, configurationRestartPending
			}
		}
		if result.Live {
			live.State, live.Reason = deploymentstatus.ScopePublished, "live_update_due"
		}
	default:
		reason := result.State
		if reason == "" {
			reason = "configuration_unreported"
		}
		restart = deploymentstatus.ScopeDelivery{State: deploymentstatus.ScopeUnconfirmed, Reason: reason}
		live = restart
	}
	if result.LiveRecovery() {
		// A Live recovery names no startup. It proves the Live files only.
		restart = deploymentstatus.ScopeDelivery{State: deploymentstatus.ScopeUnconfirmed, Reason: policy.RefreshUnconfirmed}
		if result.State == policy.RefreshChanged {
			// A pending recovery can show the published generation. Only a
			// settled recovery carries a delivery timestamp for this run.
			live.AppliedGeneration = 0
		}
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
