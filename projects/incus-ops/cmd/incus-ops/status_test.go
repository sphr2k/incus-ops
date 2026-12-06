package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/deploymentstatus"
)

func TestStatusCommandAndSanitizedResourceViews(t *testing.T) {
	status := deploymentstatus.Deployment{
		SchemaVersion: 1, ServerID: uuid.New(), ControllerID: uuid.New(), Project: "example",
		PublishedAt: time.Now().Add(-time.Second),
		Resources: []deploymentstatus.Resource{{
			Kind: "Instance", Name: "demo", Project: "example", Accepted: true,
			Diff:           deploymentstatus.Diff{State: "Drifted", Reason: "managed_fields_differ", Fields: []string{"config"}},
			Reconciliation: deploymentstatus.Condition{State: deploymentstatus.Pending, Reason: "action_pending"},
		}},
	}
	raw, err := json.Marshal(status)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "status.json")
	if err := os.WriteFile(file, raw, 0600); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		command []string
		field   string
		want    int
	}{
		{[]string{"status"}, "schemaVersion", 0},
		{[]string{"get", "instance", "demo"}, "resources", 0},
		{[]string{"describe", "instance", "demo"}, "accepted", 0},
		{[]string{"diff", "instance", "demo"}, "fields", 0},
		{[]string{"describe", "instance", "missing"}, "", 1},
		{[]string{"status", "--expect-revision", strings.Repeat("a", 40)}, "", 2},
		{[]string{"status", "--expect-revision", strings.Repeat("a", 40), "--expect-digest", "sha256:" + strings.Repeat("b", 64)}, "", 2},
		{[]string{"status", "--expect-revision="}, "", 2},
	} {
		var out, diagnostics bytes.Buffer
		if got := run(append(test.command, "--status-file", file, "-o", "json"), &out, &diagnostics); got != test.want {
			t.Fatalf("%q exit %d, want %d: %s", test.command, got, test.want, diagnostics.String())
		}
		if test.want != 0 {
			if out.Len() != 0 {
				t.Fatalf("%q unexpectedly emitted stdout: %s", test.command, out.String())
			}
			continue
		}
		var payload map[string]any
		if json.Unmarshal(out.Bytes(), &payload) != nil || payload[test.field] == nil || diagnostics.Len() != 0 {
			t.Fatalf("%q emitted stdout %q and stderr %q", test.command, out.String(), diagnostics.String())
		}
	}
}

func TestStatusVolumePoolDisambiguation(t *testing.T) {
	status := deploymentstatus.Deployment{PublishedAt: time.Now(), Resources: []deploymentstatus.Resource{
		{Kind: "StorageVolume", Name: "demo", Pool: "fast"},
		{Kind: "StorageVolume", Name: "demo", Pool: "bulk"},
	}}
	var output bytes.Buffer
	parts := []string{"storagevolume", "demo"}
	if err := writeStatus(&output, "describe", "json", parts, "", status); err == nil {
		t.Fatal("ambiguous volume name was silently accepted")
	}
	if err := writeStatus(&output, "describe", "json", parts, "bulk", status); err != nil {
		t.Fatal(err)
	}
	var item deploymentstatus.Resource
	if err := json.Unmarshal(output.Bytes(), &item); err != nil || item.Pool != "bulk" {
		t.Fatalf("selected %+v, %v", item, err)
	}
}
