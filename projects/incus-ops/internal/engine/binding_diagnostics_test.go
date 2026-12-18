package engine

import (
	"errors"
	"strings"
	"testing"

	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
	"github.com/sphr2k/incus-ops/internal/reconcile"
)

func TestBindingErrorGranularDiagnostics(t *testing.T) {
	err := &bindingError{
		reason:     "secret_key_missing",
		detail:     `required material source or key is missing: key "DB_PASS" in doppler:app/prod`,
		actionable: true,
		nextStep:   "Create or verify the missing secret key in the SecretProvider.",
	}
	if !errors.Is(err, errBinding) {
		t.Fatal("bindingError must unwrap to errBinding")
	}
	if got := statusReason(err); got != "secret_key_missing" {
		t.Fatalf("statusReason = %q, want secret_key_missing", got)
	}
	reason, detail, actionable, nextStep := statusDiagnostic(err)
	if reason != "secret_key_missing" || !actionable || !strings.Contains(detail, "DB_PASS") || nextStep == "" {
		t.Fatalf("unexpected diagnostic: reason=%q detail=%q actionable=%v nextStep=%q", reason, detail, actionable, nextStep)
	}
}

func TestNativeResourceSurfacesUnappliedConfigurationAndBindingDetail(t *testing.T) {
	rev := journal.Revision{Commit: strings.Repeat("a", 40)}
	n := node{
		key: manifest.Identity{Kind: manifest.InstanceKind, Project: "demo", Name: "app"},
		instance: &manifest.Instance{
			Metadata: manifest.Metadata{Name: "app", Project: "demo"},
			Spec: manifest.InstanceSpec{
				PowerState:        "Running",
				ConfigurationRefs: []manifest.NamedReference{{Name: "app-config"}},
			},
		},
		binding: &manifest.InstanceBinding{Project: "demo", Instance: "app", Provider: policy.Doppler},
		bound:   true,
	}
	action := actionStatus{
		Revision:   rev,
		Reason:     "secret_key_missing",
		Detail:     `key "API_KEY" missing (Configuration app-config, provider doppler)`,
		Actionable: true,
		NextStep:   "Create or verify the missing secret key in the SecretProvider.",
	}
	live := &api.Instance{
		Name:       "app",
		Project:    "demo",
		StatusCode: api.Stopped,
	}

	st := state.WrapCore(inmem.NewState())
	p := &statusPublisher{project: "demo", runtime: &Runtime{st: st}}
	item := p.nativeResource(t.Context(), sourceSpec{Revision: rev}, "instance/demo/app", n, journal.Entry{}, action, live, false)
	if item.Reconciliation.Reason != "secret_key_missing" {
		t.Fatalf("reason = %q, want secret_key_missing", item.Reconciliation.Reason)
	}
	if !item.Actionable || !strings.Contains(item.Detail, "app-config") || item.NextStep == "" {
		t.Fatalf("expected actionable diagnostic with app-config detail, got %+v", item)
	}
}


func TestStartExitedStatusDiagnosticIncludesConsoleTail(t *testing.T) {
	err := &reconcile.StartExitedError{ConsoleTail: "/entrypoint.sh: nc: not found"}
	reason, detail, actionable, nextStep := statusDiagnostic(err)
	if reason != "instance_exited_after_start" {
		t.Fatalf("reason = %q, want instance_exited_after_start", reason)
	}
	if !actionable || detail != "/entrypoint.sh: nc: not found" || nextStep == "" {
		t.Fatalf("unexpected diagnostic: detail=%q actionable=%v nextStep=%q", detail, actionable, nextStep)
	}
}

func TestFormatSourceMissingDiagnosticForDoppler(t *testing.T) {
	rawErr := errors.New(`required material source or key is missing: key "DB_PASS" in doppler:app/prod`)
	detail, nextStep := formatSourceMissingDiagnostic(rawErr, policy.Binding{Provider: "doppler"})
	if !strings.Contains(detail, `Missing secret "DB_PASS" in SecretProvider/doppler (app/prod)`) {
		t.Fatalf("unexpected detail: %q", detail)
	}
	if nextStep != "Run: doppler secrets set DB_PASS --project app --config prod" {
		t.Fatalf("unexpected nextStep: %q", nextStep)
	}
	enriched := enrichBindingConfigContext(&bindingError{
		reason:     "secret_key_missing",
		detail:     detail,
		actionable: true,
		nextStep:   nextStep,
	}, node{
		instance: &manifest.Instance{
			Spec: manifest.InstanceSpec{
				ConfigurationRefs: []manifest.NamedReference{{Name: "app-config"}},
			},
		},
	})
	if !strings.Contains(enriched.Error(), "referenced by Configuration/app-config") {
		t.Fatalf("expected Configuration/app-config in enriched error, got %q", enriched.Error())
	}
}
