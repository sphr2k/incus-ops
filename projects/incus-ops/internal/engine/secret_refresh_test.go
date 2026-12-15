package engine

import (
	"testing"

	"github.com/sphr2k/incus-ops/internal/policy"
)

// Only a changed Restart scope whose restart is not authorized is reported as
// pending; everything else is an ordinary change the reconciler will activate.
func TestUnauthorizedRestartScopeChangeIsReportedAsPending(t *testing.T) {
	for _, test := range []struct {
		name          string
		restart, live bool
		authorized    bool
		want          string
	}{
		{"restart scope, not authorized", true, false, false, "configuration_restart_pending"},
		{"both scopes, not authorized", true, true, false, "configuration_restart_pending"},
		{"restart scope, authorized", true, false, true, policy.RefreshChanged},
		{"live scope, not authorized", false, true, false, policy.RefreshChanged},
		{"live scope, authorized", false, true, true, policy.RefreshChanged},
	} {
		result := policy.RefreshResult{State: policy.RefreshChanged, Restart: test.restart, Live: test.live}
		if got := changedReason(result, test.authorized); got != test.want {
			t.Errorf("%s: reason = %q, want %q", test.name, got, test.want)
		}
	}
}

// A broker that does not name scopes is only trusted to have changed live
// when the binding cannot have changed any other way.
func TestLiveOnlyBindingHasNoRestartScopedOutput(t *testing.T) {
	live := map[string]string{"/run/app/live": policy.ActivationLive}
	for _, test := range []struct {
		name  string
		grant policy.Binding
		want  bool
	}{
		{"only live files", policy.Binding{Files: map[string]string{"/run/app/live": "a"}, FileActivations: live}, true},
		{"live file and env", policy.Binding{Env: map[string]string{"VALUE": "a"}, Files: map[string]string{"/run/app/live": "a"}, FileActivations: live}, false},
		{"live and restart file", policy.Binding{Files: map[string]string{"/run/app/live": "a", "/run/app/restart": "b"},
			FileActivations: map[string]string{"/run/app/live": policy.ActivationLive, "/run/app/restart": policy.ActivationRestart}}, false},
		{"file without declared activation", policy.Binding{Files: map[string]string{"/run/app/file": "a"}}, false},
		{"only env", policy.Binding{Env: map[string]string{"VALUE": "a"}}, false},
		{"no outputs", policy.Binding{}, false},
	} {
		if got := liveOnly(test.grant); got != test.want {
			t.Errorf("%s: liveOnly = %t, want %t", test.name, got, test.want)
		}
	}
}
