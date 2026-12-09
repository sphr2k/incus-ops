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
		ActiveRevision: strings.Repeat("a", 40), AppliedRevision: strings.Repeat("a", 40),
		PublishedAt: time.Now().Add(-time.Second),
		Resources: []deploymentstatus.Resource{
			{
				Kind: "Instance", Name: "demo", Project: "example", Accepted: true,
				Diff:           deploymentstatus.Diff{State: "Drifted", Reason: "managed_fields_differ", Fields: []string{"config"}},
				Reconciliation: deploymentstatus.Condition{State: deploymentstatus.Pending, Reason: "action_pending"},
			},
			{
				Kind: "Instance", Name: "clean", Project: "example", Accepted: true,
				Diff:           deploymentstatus.Diff{State: "InSync", Reason: "in_sync"},
				Reconciliation: deploymentstatus.Condition{State: deploymentstatus.Verified, Reason: "in_sync"},
			},
		},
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
		command    []string
		field      string
		want       int
		expectJSON bool
	}{
		{[]string{"status"}, "schemaVersion", 0, true},
		{[]string{"get", "instance", "demo"}, "resources", 0, true},
		{[]string{"get", "instances"}, "resources", 0, true},
		{[]string{"describe", "instance", "demo"}, "accepted", 0, true},
		{[]string{"diff", "instance", "clean"}, "state", 0, true},
		{[]string{"diff", "instance", "demo"}, "fields", 1, true},
		{[]string{"diff"}, "drifted", 1, true},
		{[]string{"describe", "instance", "missing"}, "", 2, false},
		{[]string{"status", "--expect-revision", strings.Repeat("a", 40)}, "", 2, false},
		{[]string{"status", "--expect-revision", strings.Repeat("a", 40), "--expect-digest", "sha256:" + strings.Repeat("b", 64)}, "", 2, false},
		{[]string{"status", "--expect-revision="}, "", 2, false},
	} {
		var out, diagnostics bytes.Buffer
		if got := run(append(test.command, "--status-file", file, "-o", "json"), &out, &diagnostics); got != test.want {
			t.Fatalf("%q exit %d, want %d: stdout=%q stderr=%q", test.command, got, test.want, out.String(), diagnostics.String())
		}
		if !test.expectJSON {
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

	// Verify human and yaml rendering work cleanly
	for _, args := range [][]string{
		{"status", "--status-file", file},
		{"status", "--status-file", file, "-o", "yaml"},
		{"get", "instances", "--status-file", file},
		{"describe", "instance", "demo", "--status-file", file},
		{"diff", "instance", "clean", "--status-file", file},
	} {
		var out, diagnostics bytes.Buffer
		if got := run(args, &out, &diagnostics); got != 0 || out.Len() == 0 || diagnostics.Len() != 0 {
			t.Fatalf("%v exit=%d stdout=%q stderr=%q", args, got, out.String(), diagnostics.String())
		}
	}
}

func TestStatusVolumePoolDisambiguation(t *testing.T) {
	status := deploymentstatus.Deployment{
		SchemaVersion: 1,
		ServerID:      uuid.New(),
		ControllerID:  uuid.New(),
		Project:       "example",
		PublishedAt:   time.Now().Add(-time.Second),
		Resources: []deploymentstatus.Resource{
			{Kind: "StorageVolume", Name: "demo", Pool: "fast"},
			{Kind: "StorageVolume", Name: "demo", Pool: "bulk"},
		},
	}
	raw, err := json.Marshal(status)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "status.json")
	if err := os.WriteFile(file, raw, 0600); err != nil {
		t.Fatal(err)
	}

	var out, diagnostics bytes.Buffer
	if got := run([]string{"describe", "storagevolume", "demo", "--status-file", file, "-o", "json"}, &out, &diagnostics); got != 2 {
		t.Fatalf("ambiguous volume exited %d, want 2: %s", got, diagnostics.String())
	}

	out.Reset()
	diagnostics.Reset()
	if got := run([]string{"describe", "volumes", "demo", "--pool", "bulk", "--status-file", file, "-o", "json"}, &out, &diagnostics); got != 0 {
		t.Fatalf("disambiguated volume exited %d, want 0: %s", got, diagnostics.String())
	}
	var item deploymentstatus.Resource
	if err := json.Unmarshal(out.Bytes(), &item); err != nil || item.Pool != "bulk" {
		t.Fatalf("selected %+v, %v", item, err)
	}
}
