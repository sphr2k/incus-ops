package reconcile

import (
	"context"
	"testing"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

// Activation follows the scope that actually changed, not what the binding
// contains: a mixed binding whose Live file changed is activated live.
func TestChangedScopeDecidesActivation(t *testing.T) {
	allowed, forbidden := true, false
	running := func(allowRestart *bool) manifest.InstanceSpec {
		return manifest.InstanceSpec{PowerState: "Running", AllowRestart: allowRestart}
	}
	restart, live, both := ChangedScopes{Restart: true}, ChangedScopes{Live: true}, ChangedScopes{Restart: true, Live: true}
	for _, test := range []struct {
		name       string
		changed    ChangedScopes
		spec       manifest.InstanceSpec
		running    bool
		allowPower bool
		want       activation
	}{
		{"nothing changed", ChangedScopes{}, running(&allowed), true, true, activation{}},
		{"live scope changed", live, running(&allowed), true, true, activation{live: true}},
		{"live scope changed, restart forbidden", live, running(&forbidden), true, true, activation{live: true}},
		{"live scope changed, restart undeclared", live, running(nil), true, true, activation{live: true}},
		{"live scope changed, power not delegated", live, running(&allowed), true, false, activation{live: true}},
		{"live scope changed, power unmanaged", live, manifest.InstanceSpec{PowerState: "Unmanaged"}, true, true, activation{live: true}},
		{"restart scope changed", restart, running(&allowed), true, true, activation{restart: true}},
		{"both scopes changed coalesce into one restart", both, running(&allowed), true, true, activation{restart: true}},
		{"restart scope changed, restart forbidden", restart, running(&forbidden), true, true, activation{}},
		{"restart scope changed, restart undeclared", restart, running(nil), true, true, activation{}},
		{"restart scope changed, power not delegated", restart, running(&allowed), true, false, activation{}},
		{"restart scope changed, power unmanaged", restart, manifest.InstanceSpec{PowerState: "Unmanaged", AllowRestart: &allowed}, true, true, activation{}},
		{"both scopes changed, restart forbidden: live still applies", both, running(&forbidden), true, true, activation{live: true}},
		{"restart scope changed, instance stopped", restart, running(&allowed), false, true, activation{}},
		{"live scope changed, instance stopped", live, running(&allowed), false, true, activation{}},
		{"both scopes changed, instance stopped", both, running(&allowed), false, true, activation{}},
		{"live scope changed, instance about to be stopped", live, manifest.InstanceSpec{PowerState: "Stopped"}, true, true, activation{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			refresh := &BoundRefresh{
				Changed: func(context.Context) ChangedScopes { return test.changed },
				Consume: func(context.Context, string) (bool, error) {
					t.Fatal("deciding the activation claimed the change")
					return false, nil
				},
				LiveApplied: func(context.Context) error {
					t.Fatal("deciding the activation confirmed an application")
					return nil
				},
			}
			if got := refresh.plan(t.Context(), test.spec, test.running, test.allowPower); got != test.want {
				t.Fatalf("plan = %+v, want %+v", got, test.want)
			}
		})
	}
	// Without refresh control, such as a binding with only static tree files,
	// nothing is activated.
	for _, refresh := range []*BoundRefresh{nil, {}} {
		if got := refresh.plan(t.Context(), running(&allowed), true, true); got != (activation{}) {
			t.Fatalf("plan without refresh control = %+v", got)
		}
	}
}
