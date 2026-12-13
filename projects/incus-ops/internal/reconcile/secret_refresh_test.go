package reconcile

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/journal"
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
		{"uncertain startup with authorized recovery", ChangedScopes{Recover: true}, running(&allowed), true, true, activation{recover: true}},
		{"uncertain startup with Live recovery and restart forbidden", ChangedScopes{Recover: true, Live: true}, running(&forbidden), true, true, activation{live: true}},
		{"uncertain startup with Live recovery and no power delegation", ChangedScopes{Recover: true, Live: true}, running(&allowed), true, false, activation{live: true}},
		{"uncertain startup with Live recovery and authorized restart", ChangedScopes{Recover: true, Live: true}, running(&allowed), true, true, activation{recover: true}},
		{"uncertain startup with Live recovery on stopped instance", ChangedScopes{Recover: true, Live: true}, running(&allowed), false, true, activation{}},
		{"uncertain startup without restart permission", ChangedScopes{Recover: true}, running(&forbidden), true, true, activation{}},
		{"uncertain startup on stopped instance", ChangedScopes{Recover: true}, running(&allowed), false, true, activation{}},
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
				RecoverStartup: func(context.Context) *journal.RecoveryStop {
					t.Fatal("deciding the activation planned a recovery restart")
					return nil
				},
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

func TestLiveConfigurationExecRequiresCurrentSourceAndInstance(t *testing.T) {
	a, f, store, rev, _ := testApplier(t)
	ctx := t.Context()
	if err := a.Instance(ctx, desiredInstance(), rev); err != nil {
		t.Fatal(err)
	}
	const command = "/ops-init/incus-ops-init"
	var calls int
	opID := uuid.NewString()
	f.change(func(s *fixture) {
		s.beforeMutation = nil // The materializer uses its durable refresh claim.
		s.workload.Config["volatile.uuid"] = uuid.NewString()
		s.workload.Config["image.type"] = "oci"
		s.workload.ExpandedConfig = api.ConfigMap{
			"oci.entrypoint": command, "boot.autostart": "false", "oci.uid": "1000", "oci.gid": "1001",
		}
		s.extraRoute = func(w http.ResponseWriter, r *http.Request) bool {
			switch r.URL.Path {
			case "/1.0/instances/" + name + "/exec":
				calls++
				req := decode[api.InstanceExecPost](t, r)
				if r.Method != http.MethodPost || req.User != 1000 || req.Group != 1001 ||
					!slices.Equal(req.Command, []string{command, "materialize", "-contract", contractTarget + "/" + contractFile}) {
					t.Errorf("unexpected materializer request: %+v", req)
				}
				reply(w, http.StatusAccepted, api.Operation{ID: opID, StatusCode: api.Running})
				return true
			case "/1.0/operations/" + opID:
				reply(w, http.StatusOK, api.Operation{ID: opID, StatusCode: api.Success, Metadata: map[string]any{"return": 0}})
				return true
			default:
				return false
			}
		}
	})
	prior, err := a.read(ctx, instanceKey)
	if err != nil {
		t.Fatal(err)
	}
	var claimErr error
	validateClaim := func(context.Context) error { return claimErr }
	if err := a.applyLiveConfiguration(ctx, instanceKey, rev, prior, nil, command, validateClaim); err != nil {
		t.Fatalf("current instance failed to materialize: %v", err)
	}
	claimErr = errors.New("broker claim superseded")
	if err := a.applyLiveConfiguration(ctx, instanceKey, rev, prior, nil, command, validateClaim); !errors.Is(err, claimErr) {
		t.Fatalf("stale claim was not rejected: %v", err)
	}
	claimErr = nil
	f.change(func(s *fixture) { s.workload.Config["volatile.uuid"] = uuid.NewString() })
	if err := a.applyLiveConfiguration(ctx, instanceKey, rev, prior, nil, command, validateClaim); !errors.Is(err, journal.ErrStale) {
		t.Fatalf("replacement instance was not rejected: %v", err)
	}
	f.change(func(s *fixture) { s.workload.Config["volatile.uuid"] = prior.nativeUUID() })
	if _, err := store.Activate(ctx, rev, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"); err != nil {
		t.Fatal(err)
	}
	if err := a.applyLiveConfiguration(ctx, instanceKey, rev, prior, nil, command, validateClaim); !errors.Is(err, journal.ErrStale) {
		t.Fatalf("superseded source was not rejected: %v", err)
	}
	f.change(func(*fixture) {
		if calls != 1 {
			t.Errorf("dispatched %d exec requests, want one from the current revision and instance", calls)
		}
	})
}
