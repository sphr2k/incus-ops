package gitsource

import (
	"testing"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

func TestPollLoadsGitPathAssetsByExactCommitOutsideManifestSubtree(t *testing.T) {
	fixture := newGitFixture(t)
	fixture.commit("assets/app/settings.json", `{"mode":"v1"}`)
	fixture.commit("assets/gateway/routes/r1.yaml", "kind: HTTPRoute\n")
	fixture.commit("manifests/config.yaml", `
apiVersion: incus-ops.io/v1alpha1
kind: Configuration
metadata: { name: app-cfg }
spec:
  env:
    SETTINGS: { valueFrom: { gitPath: assets/app/settings.json } }
  files:
    /etc/gateway/routes:
      valueFrom: { gitPath: assets/gateway/routes }
---
apiVersion: incus-ops.io/v1alpha1
kind: Instance
metadata: { name: app }
spec:
  powerState: Stopped
  rootLifecycle: Persistent
  updatePolicy: Manual
  deletionPolicy: Retain
  configurationRefs: [{ name: app-cfg }]
  incus:
    type: container
    source: { type: image, protocol: oci, server: https://ghcr.io, alias: example/app@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef }
`)

	source := fixture.source()
	res, err := source.Poll(t.Context())
	if err != nil || !res.Fresh || !res.Changed {
		t.Fatalf("initial poll with gitPath assets failed: %+v, err=%v", res, err)
	}
	set, err := res.Snapshot.Manifests()
	if err != nil {
		t.Fatalf("Manifests() failed: %v", err)
	}
	compiled, err := set.CompileInstanceConfigurations()
	if err != nil {
		t.Fatalf("CompileInstanceConfigurations failed: %v", err)
	}
	id := manifest.Identity{Kind: manifest.InstanceKind, Project: fixture.config.Project, Name: "app"}
	cfg := compiled[id]
	if cfg.StaticEnv["SETTINGS"] != `{"mode":"v1"}` {
		t.Fatalf("unexpected gitPath env: %+v", cfg.StaticEnv)
	}
	if len(cfg.StaticFiles) != 1 || !cfg.StaticFiles[0].IsTree || cfg.StaticFiles[0].Files["r1.yaml"] != "kind: HTTPRoute\n" {
		t.Fatalf("unexpected gitPath tree files: %+v", cfg.StaticFiles)
	}

	// Snapshot round-trip preserves gitPath assets for restart restore before next Git poll.
	raw, err := manifest.EncodeSnapshot(set)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := manifest.DecodeSnapshot(raw)
	if err != nil {
		t.Fatal(err)
	}
	if string(restored.Assets["assets/app/settings.json"].Data) != `{"mode":"v1"}` {
		t.Fatalf("journal snapshot did not preserve gitPath asset: %+v", restored.Assets)
	}

	// Out-of-root gitPath must be rejected without losing last verified snapshot.
	fixture.commit("other/secret.txt", "nope")
	fixture.commit("manifests/config.yaml", `
apiVersion: incus-ops.io/v1alpha1
kind: Configuration
metadata: { name: app-cfg }
spec:
  env:
    SETTINGS: { valueFrom: { gitPath: other/secret.txt } }
`)
	bad, err := source.Poll(t.Context())
	if err == nil || bad.Fresh || bad.Snapshot.Revision != res.Snapshot.Revision {
		t.Fatalf("out-of-root gitPath should be rejected: %+v, err=%v", bad, err)
	}
}
