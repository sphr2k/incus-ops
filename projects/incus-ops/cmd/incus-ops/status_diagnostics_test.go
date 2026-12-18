package main

import (
	"bytes"
	"encoding/json"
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
				Detail:          `Missing secret "API_KEY" in SecretProvider/doppler (clirelay/prod) (referenced by Configuration/clirelay-env)`,
				Actionable:      true,
				NextStep:        "Run: doppler secrets set API_KEY --project clirelay --config prod",
			},
			{
				Kind:           "Instance",
				Name:           "valkey",
				Project:        "demo",
				Observed:       deploymentstatus.Observed{State: "Present", Power: "Stopped"},
				Reconciliation: deploymentstatus.Condition{State: deploymentstatus.Pending, Reason: "broker_ack_missing"},
				Detail:         "Waiting for secret broker acknowledgement (Configuration/valkey-env, member node-a)",
				NextStep:       "Wait for the secret broker to confirm the configuration.",
			},
			{
				Kind:           "Instance",
				Name:           "worker",
				Project:        "demo",
				Observed:       deploymentstatus.Observed{State: "Present", Power: "Stopped"},
				Reconciliation: deploymentstatus.Condition{State: deploymentstatus.Pending, Reason: "instance_exited_after_start"},
				Detail:         "/entrypoint.sh: nc: not found",
				Actionable:     true,
				NextStep:       "Fix the container startup error shown in the console output and re-sync.",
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
		`Missing secret "API_KEY" in SecretProvider/doppler (clirelay/prod)`,
		"doppler secrets set API_KEY --project clirelay --config prod",
		"Transient",
		"Waiting for secret broker acknowledgement (Configuration/valkey-env, member node-a)",
		"Instance/worker",
		"Container exited after start: /entrypoint.sh: nc: not found",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("status output missing %q:\n%s", want, out)
		}
	}
	for _, jargon := range []string{"secret_key_missing", "broker_ack_missing", "instance_exited_after_start"} {
		if strings.Contains(out, jargon) {
			t.Fatalf("human status output should not expose raw reason code %q:\n%s", jargon, out)
		}
	}

	// Machine-readable JSON output must still preserve raw reason codes.
	encoded, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"reason":"secret_key_missing"`) ||
		!strings.Contains(string(encoded), `"reason":"instance_exited_after_start"`) {
		t.Fatalf("JSON output must preserve machine-readable reason codes: %s", string(encoded))
	}

	// Describe output should show the plain-language Blocker row and Next step.
	var descBuf bytes.Buffer
	if err := renderResourceDescribe(&descBuf, report.Resources[2], 120); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(descBuf.String(), "Container exited after start: /entrypoint.sh: nc: not found") {
		t.Fatalf("describe output missing plain-language blocker:\n%s", descBuf.String())
	}

	blockers := extractSyncBlockers(report)
	if len(blockers) != 3 {
		t.Fatalf("expected 3 blockers, got %d", len(blockers))
	}
	sig := formatBlockerSignature(*report.Overall, blockers)
	if !strings.Contains(sig, `Instance/clirelay [actionable] Missing secret "API_KEY"`) ||
		!strings.Contains(sig, "Instance/valkey [transient] Waiting for secret broker acknowledgement") ||
		!strings.Contains(sig, "Instance/worker [actionable] Container exited after start: /entrypoint.sh: nc: not found") {
		t.Fatalf("unexpected blocker signature: %q", sig)
	}
}
