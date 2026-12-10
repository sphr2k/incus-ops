package reconcile

import (
	"context"
	"testing"

	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
)

// Activation follows the scope that actually changed, not what the binding
// contains: a mixed binding whose Live file changed is activated live.
func TestChangedScopeDecidesActivation(t *testing.T) {
	allowed, forbidden := true, false
	running := func(allowRestart *bool) manifest.InstanceSpec {
		return manifest.InstanceSpec{PowerState: "Running", AllowRestart: allowRestart}
	}
	for _, test := range []struct {
		name       string
		changed    string
		spec       manifest.InstanceSpec
		running    bool
		allowPower bool
		want       refreshAction
	}{
		{"nothing changed", "", running(&allowed), true, true, refreshNone},
		{"live scope changed", policy.ActivationLive, running(&allowed), true, true, refreshLive},
		{"live scope changed, restart forbidden", policy.ActivationLive, running(&forbidden), true, true, refreshLive},
		{"live scope changed, restart undeclared", policy.ActivationLive, running(nil), true, true, refreshLive},
		{"live scope changed, power not delegated", policy.ActivationLive, running(&allowed), true, false, refreshLive},
		{"live scope changed, power unmanaged", policy.ActivationLive, manifest.InstanceSpec{PowerState: "Unmanaged"}, true, true, refreshLive},
		{"restart scope changed", policy.ActivationRestart, running(&allowed), true, true, refreshRestart},
		{"restart scope changed, restart forbidden", policy.ActivationRestart, running(&forbidden), true, true, refreshBlocked},
		{"restart scope changed, restart undeclared", policy.ActivationRestart, running(nil), true, true, refreshBlocked},
		{"restart scope changed, power not delegated", policy.ActivationRestart, running(&allowed), true, false, refreshBlocked},
		{"restart scope changed, power unmanaged", policy.ActivationRestart, manifest.InstanceSpec{PowerState: "Unmanaged", AllowRestart: &allowed}, true, true, refreshBlocked},
		{"restart scope changed, instance stopped", policy.ActivationRestart, running(&allowed), false, true, refreshNone},
		{"live scope changed, instance stopped", policy.ActivationLive, running(&allowed), false, true, refreshNone},
		{"unknown scope", "Sometimes", running(&allowed), true, true, refreshNone},
	} {
		t.Run(test.name, func(t *testing.T) {
			refresh := &BoundRefresh{
				Changed: func(context.Context) string { return test.changed },
				Consume: func(context.Context, string) (bool, error) {
					t.Fatal("deciding the activation claimed the change")
					return false, nil
				},
			}
			if got := refresh.plan(t.Context(), test.spec, test.running, test.allowPower); got != test.want {
				t.Fatalf("plan = %d, want %d", got, test.want)
			}
		})
	}
	// Without refresh control, such as a binding with only static tree files,
	// nothing is activated.
	for _, refresh := range []*BoundRefresh{nil, {}} {
		if got := refresh.plan(t.Context(), running(&allowed), true, true); got != refreshNone {
			t.Fatalf("plan without refresh control = %d", got)
		}
	}
}
