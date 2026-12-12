package gitsource

import (
	"strings"
	"testing"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

func TestPollAcceptsManifestMappingThenRejectsBadForeignRevision(t *testing.T) {
	fixture := newGitFixture(t)
	const digest = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	good := `
apiVersion: incus-ops.io/v1alpha1
kind: ManifestMapping
metadata: { name: public-gateway }
spec:
  match:
    - apiVersion: gateway.networking.k8s.io/v1
      kinds: [HTTPRoute]
      matchLabels: {incus-ops.io/target: public}
---
apiVersion: incus-ops.io/v1alpha1
kind: ManifestMapping
metadata: { name: gateway-bootstrap }
spec:
  match:
    - apiVersion: example.test/v1
      kinds: [StartupConfig]
---
apiVersion: example.test/v1
kind: StartupConfig
settings: { enabled: true }
---
apiVersion: incus-ops.io/v1alpha1
kind: Configuration
metadata: { name: gateway-resources }
spec:
  files:
    /etc/gateway/standalone.yaml:
      manifestMappingRef: { name: gateway-bootstrap }
    /dev/shm/envoy-gateway/resources:
      tree:
        native:
          manifestMappingRef: { name: public-gateway }
---
apiVersion: incus-ops.io/v1alpha1
kind: Instance
metadata: { name: gateway }
spec:
  powerState: Stopped
  rootLifecycle: Persistent
  updatePolicy: Manual
  deletionPolicy: Retain
  configurationRefs: [{ name: gateway-resources }]
  incus:
    type: container
    source: { type: image, protocol: oci, server: https://ghcr.io, alias: envoy/gateway@sha256:` + digest + ` }
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: app
  namespace: default
  labels: {incus-ops.io/target: public}
spec: { hostnames: [ok.example.test] }
`
	fixture.commit("manifests/gateway.yaml", good)

	source := fixture.source()
	res, err := source.Poll(t.Context())
	if err != nil || !res.Fresh || !res.Changed {
		t.Fatalf("mapping revision poll failed: %+v, err=%v", res, err)
	}
	set, err := res.Snapshot.Manifests()
	if err != nil {
		t.Fatalf("Manifests(): %v", err)
	}
	compiled, err := set.CompileInstanceConfigurations()
	if err != nil {
		t.Fatal(err)
	}
	id := manifest.Identity{Kind: manifest.InstanceKind, Project: fixture.config.Project, Name: "gateway"}
	if first := compiled[id].StaticFiles[0]; first.Target != "/dev/shm/envoy-gateway/resources" {
		t.Fatalf("unexpected first target %s", first.Target)
	}
	singleton := compiled[id].StaticFiles[1]
	if singleton.Target != "/etc/gateway/standalone.yaml" || singleton.IsTree ||
		!strings.Contains(singleton.Content, "StartupConfig") {
		t.Fatalf("singleton projection is missing: %+v", singleton)
	}
	files := compiled[id].StaticFiles[0].Files
	mapped := files["native/gateway.networking.k8s.io__HTTPRoute__default__app.yaml"]
	if !strings.Contains(mapped, "ok.example.test") {
		t.Fatalf("expected mapped route content, got %+v", files)
	}

	raw, err := manifest.EncodeSnapshot(set)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := manifest.DecodeSnapshot(raw)
	if err != nil {
		t.Fatal(err)
	}
	restoredCompiled, err := restored.CompileInstanceConfigurations()
	if err != nil {
		t.Fatal(err)
	}
	if restoredCompiled[id].StaticFiles[0].Files["native/gateway.networking.k8s.io__HTTPRoute__default__app.yaml"] == "" {
		t.Fatal("snapshot restore lost mapped static files")
	}

	acceptedRevision := res.Snapshot.Revision
	bad := good + "\n---\napiVersion: example.test/v1\nkind: StartupConfig\n"
	fixture.commit("manifests/gateway.yaml", bad)
	rejected, err := source.Poll(t.Context())
	if err == nil || rejected.Fresh || rejected.Snapshot.Revision != acceptedRevision {
		t.Fatalf("bad foreign revision should be rejected: %+v, err=%v", rejected, err)
	}
	kept, err := rejected.Snapshot.Manifests()
	if err != nil {
		t.Fatal(err)
	}
	keptCompiled, err := kept.CompileInstanceConfigurations()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(keptCompiled[id].StaticFiles[0].Files["native/gateway.networking.k8s.io__HTTPRoute__default__app.yaml"], "ok.example.test") {
		t.Fatal("rejected candidate replaced accepted mapped assets")
	}
}
