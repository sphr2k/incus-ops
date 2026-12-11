package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// managementDirs writes a base revision and a candidate derived from it.
func managementDirs(t *testing.T, edit func(string) string) (string, string) {
	t.Helper()
	doc, err := os.ReadFile(filepath.Join("..", "..", "internal", "management", "testdata", "cross-release", "minimal", "all.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	base, next := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(base, "all.yaml"), doc, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(next, "all.yaml"), []byte(edit(string(doc))), 0600); err != nil {
		t.Fatal(err)
	}
	return base, next
}

func runValidate(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := run(append([]string{"validate"}, args...), &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func TestValidateRejectsUnapprovedManagementChange(t *testing.T) {
	limit := func(doc string) string {
		return strings.Replace(doc, `oci.entrypoint: "/ko-app/incus-ops broker run"`,
			`oci.entrypoint: "/ko-app/incus-ops broker run"`+"\n      limits.memory: \"512MiB\"", 1)
	}
	base, next := managementDirs(t, limit)
	code, _, stderr := runValidate(t, "--management-base", base, next)
	if code != 1 || !strings.Contains(stderr, "incus-ops.io/approve-management-change") ||
		!strings.Contains(stderr, "Instance broker: spec.incus.config.limits.memory") {
		t.Fatalf("unapproved change: code %d stderr %q", code, stderr)
	}
	from := strings.Fields(stderr[strings.Index(stderr, "changes from ")+len("changes from "):])[0]

	approve := func(doc string) string {
		return strings.Replace(limit(doc), "kind: \"IncusOps\"\nmetadata:\n  name: \"incus-ops\"",
			"kind: \"IncusOps\"\nmetadata:\n  name: \"incus-ops\"\n  annotations:\n    incus-ops.io/approve-management-change: \""+from+"\"", 1)
	}
	base, next = managementDirs(t, approve)
	code, stdout, stderr := runValidate(t, "-o", "json", "--management-base", base, next)
	if code != 0 || !strings.Contains(stdout, `"managementChange": "approved"`) || !strings.Contains(stderr, "approved management identity change") {
		t.Fatalf("approved change: code %d stdout %q stderr %q", code, stdout, stderr)
	}

	// The handoff cannot change the entrypoint, so approval does not help.
	entrypoint := func(doc string) string {
		return strings.Replace(approve(doc), "incus-ops broker run", "incus-ops broker run -v", 1)
	}
	base, next = managementDirs(t, entrypoint)
	if code, _, stderr := runValidate(t, "--management-base", base, next); code != 1 || !strings.Contains(stderr, "cannot execute") {
		t.Fatalf("non-executable change: code %d stderr %q", code, stderr)
	}
}

func TestValidateAcceptsReleaseUpgradeAndUnchangedManagement(t *testing.T) {
	digest := func(doc string) string { return strings.ReplaceAll(doc, strings.Repeat("3", 64), strings.Repeat("4", 64)) }
	base, next := managementDirs(t, digest)
	if code, stdout, stderr := runValidate(t, "-o", "json", "--management-base", base, next); code != 0 ||
		!strings.Contains(stdout, `"managementChange": "upgrade"`) || stderr != "" {
		t.Fatalf("release upgrade: code %d stdout %q stderr %q", code, stdout, stderr)
	}
	base, next = managementDirs(t, func(doc string) string { return doc })
	if code, stdout, _ := runValidate(t, "-o", "json", "--management-base", base, next); code != 0 ||
		!strings.Contains(stdout, `"managementChange": "unchanged"`) {
		t.Fatalf("unchanged: code %d stdout %q", code, stdout)
	}
}

func TestValidateSkipsAnInvalidBase(t *testing.T) {
	base, next := managementDirs(t, func(doc string) string { return doc })
	if err := os.WriteFile(filepath.Join(base, "broken.yaml"), []byte("apiVersion: incus-ops.io/v1alpha1\nkind: Instance\nmetadata: {name: x}\nspec: 1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := runValidate(t, "-o", "json", "--management-base", base, next)
	if code != 0 || !strings.Contains(stdout, `"managementChange": "unknown"`) || !strings.Contains(stderr, "base revision does not validate") {
		t.Fatalf("invalid base: code %d stdout %q stderr %q", code, stdout, stderr)
	}
}
