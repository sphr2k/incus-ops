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
