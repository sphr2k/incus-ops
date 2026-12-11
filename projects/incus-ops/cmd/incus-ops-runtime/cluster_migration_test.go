package main

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
)

const migrationConfig = `{
  "standaloneMember": "node-a",
  "members": [
    {"name": "node-a", "enrollment": "aaaaaaaa-0000-4000-8000-000000000001", "pools": ["local"],
     "broker": {"origin": "https://192.0.2.10:7443", "epoch": "eeeeeeee-0000-4000-8000-00000000000a",
                "pins": ["1111111111111111111111111111111111111111111111111111111111111111"]}}
  ]
}`

func TestMigrateClusterDryRunPrintsASummaryAndLeavesTheJournalDirectoryUnchanged(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	path := filepath.Join(dir, "journal")
	controller := uuid.New()
	store, err := journal.Initialize(ctx, path, journal.Binding{Controller: controller, Server: uuid.New(), Source: uuid.New()})
	if err != nil {
		t.Fatal(err)
	}
	set, err := manifest.Decode("lab", strings.NewReader(`{apiVersion: "incus-ops.io/v1alpha1", kind: Instance, metadata: {name: app}, spec: {incus: {type: container}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.ActivateDesiredSnapshot(ctx, journal.Revision{}, strings.Repeat("a", 40), set, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(t.TempDir(), "cluster.json")
	if err := os.WriteFile(config, []byte(migrationConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	listing := func() []string {
		items, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, item := range items {
			names = append(names, item.Name())
		}
		return names
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	names := listing()
	args := []string{"reconcile", "migrate-cluster", "-journal", path, "-cluster-config", config, "-controller-id", controller.String()}

	var stdout, stderr bytes.Buffer
	if code := run(args, &stdout, &stderr); code != 2 || !strings.Contains(stderr.String(), "-dry-run") {
		t.Fatalf("migration without -dry-run = %d, %q", code, &stderr)
	}
	stdout.Reset()
	stderr.Reset()
	if code := run(append(args, "-dry-run"), &stdout, &stderr); code != 0 {
		t.Fatalf("dry run = %d, %q", code, &stderr)
	}
	for _, want := range []string{"member: node-a", "snapshot instances: 1", "result: the journal would migrate"} {
		if !strings.Contains(stdout.String(), want) {
			t.Fatalf("summary lacks %q: %s", want, &stdout)
		}
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) || !slices.Equal(listing(), names) {
		t.Fatal("dry run changed the journal directory")
	}
}
