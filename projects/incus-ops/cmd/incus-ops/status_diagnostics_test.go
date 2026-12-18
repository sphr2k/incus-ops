package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/sphr2k/incus-ops/internal/deploymentstatus"
)

func TestRenderDeploymentStatusSurfacesBlockersAndUnappliedConfig(t *testing.T) {
	report := deploymentstatus.Deployment{
		Project:        "demo",
		ActiveRevision: strings.Repeat("a", 40),
		PublishedAt:    time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC),
		Overall:        &deploymentstatus.Condition{State: deploymentstatus.Pending, Reason: "resource_pending"},
		Resources: []deploymentstatus.Resource{
			{
				Kind:            "Instance",
				Name:            "clirelay",
				Project:         "demo",
				Observed:        deploymentstatus.Observed{State: "Present", Power: "Stopped"},
				Reconciliation:  deploymentstatus.Condition{State: deploymentstatus.Pending, Reason: "secret_key_missing"},
				Detail:          `key "API_KEY" in doppler:clirelay/prod (Configuration clirelay-env)`,
				Actionable:      true,
				NextStep:        "Create or verify the missing secret key in the SecretProvider.",
			},
			{
				Kind:           "Instance",
				Name:           "valkey",
				Project:        "demo",
				Observed:       deploymentstatus.Observed{State: "Present", Power: "Stopped"},
				Reconciliation: deploymentstatus.Condition{State: deploymentstatus.Pending, Reason: "broker_ack_missing"},
				Detail:         "broker has not acknowledged the prepared policy (member node-a)",
				NextStep:       "Wait for the broker to acknowledge the policy.",
			},
		},
	}

	var buf bytes.Buffer
	if err := renderDeploymentStatus(&buf, report, 120); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	for _, want := range []string{
		"— (not yet applied)",
		"BLOCKERS",
		"Instance/clirelay",
		"Actionable",
		"secret_key_missing",
		"ops-file-*",
		"Transient",
		"broker_ack_missing",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("status output missing %q:\n%s", want, out)
		}
	}

	blockers := extractSyncBlockers(report)
	if len(blockers) != 2 {
		t.Fatalf("expected 2 blockers, got %d", len(blockers))
	}
	sig := formatBlockerSignature(*report.Overall, blockers)
	if !strings.Contains(sig, "actionable: secret_key_missing") || !strings.Contains(sig, "transient: broker_ack_missing") {
		t.Fatalf("unexpected blocker signature: %q", sig)
	}
}
