package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

func TestPlanLifecycleManagementAndPrune(t *testing.T) {
	const example = "../../examples/monitoring/gitops"
	const current = "incus-ops.io/v1alpha1"
	const preview = "incus-ops.io/v1alpha3"
	entries, err := os.ReadDir(example)
	if err != nil {
		t.Fatal(err)
	}
	for _, override := range []string{"", "  prune: false\n"} {
		proposed := t.TempDir()
		for _, entry := range entries {
			data, err := os.ReadFile(filepath.Join(example, entry.Name()))
			if err != nil {
				t.Fatal(err)
			}
			if entry.Name() == "management.yaml" {
				text := strings.ReplaceAll(string(data), current, preview)
				data = []byte(strings.Replace(text, "spec:\n", "spec:\n"+override, 1))
			}
			if err := os.WriteFile(filepath.Join(proposed, entry.Name()), data, 0600); err != nil {
				t.Fatal(err)
			}
		}

		var stdout, stderr bytes.Buffer
		if code := run([]string{"plan", "lifecycle", "-o", "json", example, proposed}, &stdout, &stderr); code != 0 {
			t.Fatalf("plan exited with %d: %s", code, &stderr)
		}
		var plan manifest.LifecycleMigration
		if err := json.Unmarshal(stdout.Bytes(), &plan); err != nil {
			t.Fatal(err)
		}
		if !plan.PreviewOnly || plan.PreviousPrune || plan.ProposedPrune != (override == "") {
			t.Fatalf("unexpected global prune plan: %+v", plan)
		}
		roles := 0
		for _, item := range plan.Instances {
			if item.ProposedVersion == preview {
				roles++
				if item.Proposed == nil || *item.Proposed != (manifest.Lifecycle{
					PowerState: "Running", RootLifecycle: "Persistent", UpdatePolicy: "Manual", DeletionPolicy: "Retain",
				}) {
					t.Fatalf("management lifecycle changed: %+v", item)
				}
			}
		}
		if roles != 2 {
			t.Fatalf("expected two management roles, found %d", roles)
		}
		var humanOut, humanErr bytes.Buffer
		if code := run([]string{"plan", "lifecycle", example, proposed}, &humanOut, &humanErr); code != 0 || !strings.Contains(humanOut.String(), "Lifecycle migration plan") {
			t.Fatalf("human plan failed: code=%d out=%q err=%q", code, humanOut.String(), humanErr.String())
		}
		if run([]string{"validate", proposed}, io.Discard, io.Discard) != 0 {
			t.Fatal("live validator rejected the versioned revision")
		}
	}
}
