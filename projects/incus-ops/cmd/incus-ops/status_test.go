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
		if json.Unmarshal(out.Bytes(), &payload) != nil || payload[test.field] == nil || !onlyDeprecation(diagnostics.String()) {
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
		if got := run(args, &out, &diagnostics); got != 0 || out.Len() == 0 || !onlyDeprecation(diagnostics.String()) {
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

func TestUXPolishDiffFilteringGetSummaryAndUnknownKind(t *testing.T) {
	pending := 0
	status := deploymentstatus.Deployment{
		SchemaVersion:   1,
		ServerID:        uuid.New(),
		ControllerID:    uuid.New(),
		Project:         "homelab",
		ActiveRevision:  strings.Repeat("a", 40),
		PublishedAt:     time.Now().Add(-time.Second),
		PendingOps:      &pending,
		Source:          deploymentstatus.Source{State: deploymentstatus.Unknown, Reason: "management_upgrade_blocked", CandidateRevision: strings.Repeat("c", 40)},
		Broker:          deploymentstatus.Broker{State: deploymentstatus.Verified, PolicyGeneration: 42},
		Conditions:      []deploymentstatus.Condition{{State: deploymentstatus.Unknown, Reason: "management_upgrade_blocked"}},
		Resources: []deploymentstatus.Resource{
			{
				Kind: "Configuration", Name: "cfg-a", Project: "homelab", Accepted: true,
				Diff:           deploymentstatus.Diff{State: "NotApplicable", Reason: "no_direct_native_resource"},
				Reconciliation: deploymentstatus.Condition{State: deploymentstatus.Verified, Reason: "in_sync"},
			},
			{
				Kind: "Instance", Name: "clean", Project: "homelab", Accepted: true,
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

	// diff without --all ignores NotApplicable and exits 0
	var out, errBuf bytes.Buffer
	if code := run([]string{"diff", "--status-file", file}, &out, &errBuf); code != 0 || !strings.Contains(out.String(), "No drift detected") {
		t.Fatalf("diff expected 0 / no drift, got code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}

	// diff --all includes NotApplicable
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"diff", "--all", "--status-file", file}, &out, &errBuf); code != 0 || !strings.Contains(out.String(), "cfg-a") {
		t.Fatalf("diff --all expected cfg-a, got code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}

	// get with 0 args renders kind summary table
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"get", "--status-file", file}, &out, &errBuf); code != 0 || !strings.Contains(out.String(), "Configuration") || !strings.Contains(out.String(), "Instance") {
		t.Fatalf("get 0-arg failed: code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}

	// get instances hides KIND and POOL columns
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"get", "instances", "--status-file", file}, &out, &errBuf); code != 0 || strings.Contains(out.String(), "POOL") || strings.Contains(out.String(), "KIND") {
		t.Fatalf("get instances should hide KIND/POOL: code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}

	// get unknown kind exits 2 with available kinds
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"get", "pods", "--status-file", file}, &out, &errBuf); code != 2 || !strings.Contains(errBuf.String(), "Instance") {
		t.Fatalf("get pods expected exit 2 with available kinds: code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}

	// describe 0 args non-interactive exits 2 with available kinds
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"describe", "--status-file", file}, &out, &errBuf); code != 2 || !strings.Contains(errBuf.String(), "Instance") {
		t.Fatalf("describe 0-arg expected exit 2: code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}

	// status human shows Candidate revision, Broker gen, and RESOURCES section
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"status", "--status-file", file}, &out, &errBuf); code != 0 ||
		!strings.Contains(out.String(), "Candidate revision") ||
		!strings.Contains(out.String(), "RESOURCES") ||
		!strings.Contains(out.String(), "gen 42") {
		t.Fatalf("status human missing enriched fields: code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}
}

// onlyDeprecation accepts the legacy readback deprecation notice and nothing
// else on stderr.
func onlyDeprecation(stderr string) bool {
	return stderr == "" || (strings.HasPrefix(stderr, "Deprecated: --status-file/--reconciler") && strings.Count(stderr, "\n") == 1)
}

func TestStatusPrintsRedactedSourceDetail(t *testing.T) {
	const sentinel = "fixture-secret-sentinel"
	status := deploymentstatus.Deployment{
		SchemaVersion: 1, ServerID: uuid.New(), ControllerID: uuid.New(), Project: "example",
		ActiveRevision: strings.Repeat("a", 40), PublishedAt: time.Now().Add(-time.Second),
		Source: deploymentstatus.Source{
			Condition:         deploymentstatus.Condition{State: deploymentstatus.Unknown, Reason: "management_upgrade_blocked"},
			Detail:            "management identity changes from 38dbf1080000 to 779f82b60000: handoff refused token=" + sentinel,
			CandidateRevision: strings.Repeat("b", 40),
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
	var human, diagnostics bytes.Buffer
	if got := run([]string{"status", "--status-file", file}, &human, &diagnostics); got != 0 {
		t.Fatalf("status exit %d: %s", got, diagnostics.String())
	}
	if !strings.Contains(human.String(), "Source detail") || !strings.Contains(human.String(), "management identity changes from 38dbf1080000") {
		t.Fatalf("status omits the source detail:\n%s", human.String())
	}
	var encoded bytes.Buffer
	if got := run([]string{"status", "--status-file", file, "-o", "json"}, &encoded, &diagnostics); got != 0 {
		t.Fatalf("status json exit %d: %s", got, diagnostics.String())
	}
	var payload struct {
		Source struct {
			Reason string `json:"reason"`
			Detail string `json:"detail"`
		} `json:"source"`
	}
	if err := json.Unmarshal(encoded.Bytes(), &payload); err != nil || payload.Source.Reason != "management_upgrade_blocked" ||
		!strings.HasPrefix(payload.Source.Detail, "management identity changes from") {
		t.Fatalf("json status omits the source detail: %s (%v)", encoded.String(), err)
	}
	if strings.Contains(human.String()+encoded.String(), sentinel) {
		t.Fatal("status printed a secret from the source detail")
	}
}
