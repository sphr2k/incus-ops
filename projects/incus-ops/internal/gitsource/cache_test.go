package gitsource

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

func TestDurableSnapshotUsesNewestVerifiedCommitAndAssets(t *testing.T) {
	fixture := newGitFixture(t)
	fixture.config.CachePath = filepath.Join(t.TempDir(), "snapshot")
	fixture.config.CacheOwner = "fixture"
	fixture.commit("assets/settings.txt", "a")
	a := fixture.commit("manifests/config.yaml", `
apiVersion: incus-ops.io/v1alpha1
kind: Configuration
metadata: {name: app}
spec:
  env:
    SETTINGS: {valueFrom: {gitPath: assets/settings.txt}}
`)
	source := fixture.source()
	if result, err := source.Poll(t.Context()); err != nil || !result.Fresh || result.Snapshot.Revision != a {
		t.Fatalf("fetch A: %v", err)
	}

	// Git advances without any Incus connection or activation.
	b := fixture.commit("assets/settings.txt", "b")
	if result, err := source.Poll(t.Context()); err != nil || !result.Fresh || result.Snapshot.Revision != b {
		t.Fatalf("fetch B: %v", err)
	}
	if err := source.Close(); err != nil {
		t.Fatal(err)
	}
	cache, err := os.ReadFile(fixture.config.CachePath)
	if err != nil || bytes.Contains(cache, []byte(fixture.token)) {
		t.Fatalf("cache read or credential isolation: %v", err)
	}
	// A crash can leave a partly written temporary file beside the cache.
	if err := os.WriteFile(filepath.Join(filepath.Dir(fixture.config.CachePath), ".git-snapshot-interrupted"),
		[]byte(`{"Revision":`), 0o600); err != nil {
		t.Fatal(err)
	}
	fixture.writeToken("SYNTHETIC_OFFLINE")
	restarted := fixture.source()
	got, err := restarted.PollFromAccepted(t.Context(), a)
	if err == nil || got.Fresh || got.Snapshot.Revision != b || !got.Snapshot.DescendsFrom(a) ||
		got.Snapshot.DescendsFrom(strings.Repeat("f", 40)) {
		t.Fatalf("offline restart: revision=%s fresh=%v err=%v", got.Snapshot.Revision, got.Fresh, err)
	}
	set, err := got.Snapshot.Manifests()
	if err != nil || string(set.Assets["assets/settings.txt"].Data) != "b" {
		t.Fatalf("cache did not preserve B's asset: %v", err)
	}
	fixture.config.CacheOwner = "another-deployment"
	if result, err := fixture.source().Poll(t.Context()); err == nil || result.Snapshot.Revision != "" {
		t.Fatal("foreign deployment consumed the cache")
	}

	fixture.config.CacheOwner = "fixture"
	fixture.writeToken(fixture.token)
	c := fixture.commit("manifests/broken.yaml", "spec: [\n")
	result, err := restarted.PollFromAccepted(t.Context(), a)
	if err != nil || !result.Fresh || result.Snapshot.Revision != c {
		t.Fatalf("fetch C: %v", err)
	}
	set, err = result.Snapshot.Manifests()
	if err != nil || !set.Inclusion.Unknown || len(set.StorageVolumes) != 1 {
		t.Fatalf("malformed file masked valid declarations: %v", err)
	}

	fixture.git("rm", "-r", "manifests")
	fixture.git("commit", "-m", "remove configured manifest path")
	missing, err := restarted.PollFromAccepted(t.Context(), c)
	if err == nil || missing.Fresh || missing.Snapshot.Revision != c {
		t.Fatalf("missing source path replaced the cache: %v", err)
	}
}

func TestRuntimeSnapshotIsolatesMissingReferencedFile(t *testing.T) {
	fixture := newGitFixture(t)
	fixture.config.CachePath = filepath.Join(t.TempDir(), "snapshot")
	fixture.config.CacheOwner = "fixture"
	fixture.commit("manifests/config.yaml", `
apiVersion: incus-ops.io/v1alpha1
kind: Configuration
metadata: {name: broken}
spec:
  env:
    FILE: {valueFrom: {gitPath: assets/missing.txt}}
---
apiVersion: incus-ops.io/v1alpha1
kind: Instance
metadata: {name: consumer}
spec:
  configurationRefs: [{name: broken}]
  incus:
    type: container
    source: {type: image, protocol: oci, server: https://registry.example.test, alias: fixture/image}
`)
	result, err := fixture.source().Poll(t.Context())
	if err != nil || !result.Fresh {
		t.Fatalf("poll: %v", err)
	}
	set, err := result.Snapshot.Manifests()
	consumer := manifest.Identity{Kind: manifest.InstanceKind, Project: fixture.config.Project, Name: "consumer"}
	if err != nil || set.Inclusion.Unknown || !set.Inclusion.Protects(consumer) ||
		len(set.Instances) != 0 || len(set.Configurations) != 0 || len(set.StorageVolumes) != 1 {
		t.Fatalf("missing asset should exclude only its Configuration and consumer: %+v, %v", set.Inclusion, err)
	}
}
