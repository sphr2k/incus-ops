package engine

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
)

// Runs against the isolated Incus fixture and its disposable workload container.
func TestManifestMappingConsumerOnIncus(t *testing.T) {
	dir := os.Getenv("INCUS_VOLUME_FIXTURE_TLS")
	if dir == "" {
		t.Skip("requires the isolated Incus CI fixture")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	client, err := incusapi.Connect(ctx, incusapi.Config{Endpoint: "https://127.0.0.1:8443", Project: "default", ServerCertPEM: read("server.crt"), ClientCertPEM: read("client.crt"), ClientKeyPEM: read("client.key")})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	writer, err := incusapi.NewWriter(client)
	if err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) string {
		t.Helper()
		b, err := exec.CommandContext(ctx, "sudo", append([]string{"incus"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("incus %v: %v: %s", args, err, b)
		}
		return string(b)
	}
	pool := strings.TrimSpace(run("profile", "device", "get", "default", "root", "pool"))
	source := `apiVersion: incus-ops.io/v1alpha1
kind: ManifestMapping
metadata: {name: gateway}
spec:
  match:
    - apiVersion: example.test/v1
      kinds: [Route]
---
apiVersion: incus-ops.io/v1alpha1
kind: Configuration
metadata: {name: gateway}
spec:
  files:
    /etc/mapping-fixture:
      tree:
        native:
          manifestMappingRef: {name: gateway}
---
apiVersion: incus-ops.io/v1alpha1
kind: Instance
metadata: {name: gateway}
spec:
  powerState: Running
  rootLifecycle: Persistent
  updatePolicy: Manual
  deletionPolicy: Retain
  configurationRefs: [{name: gateway}]
  incus:
    type: container
    source: {type: image, protocol: oci, server: https://ghcr.io, alias: 'example/image@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef'}
---
apiVersion: example.test/v1
kind: Route
metadata: {name: '{{ .Platform.route }}', namespace: default}
spec: {destination: synthetic-target}
`
	rendered, err := manifest.RenderSource(ctx, []manifest.SourceFile{{Name: "platform.yaml", Data: []byte("route: example\n")}, {Name: "workload.yaml.gotmpl", Data: []byte(source)}})
	if err != nil {
		t.Fatal(err)
	}
	set, err := manifest.DecodeFiles("default", rendered)
	if err != nil {
		t.Fatal(err)
	}
	compiled, err := set.CompileInstanceConfigurations()
	if err != nil {
		t.Fatal(err)
	}
	cfg := compiled[manifest.Identity{Kind: manifest.InstanceKind, Project: "default", Name: "gateway"}]
	if len(cfg.StaticFiles) != 1 || len(cfg.StaticFiles[0].Files) != 1 {
		t.Fatalf("unexpected compiled projection: %+v", cfg.StaticFiles)
	}
	owner := uuid.New()
	for rel, content := range cfg.StaticFiles[0].Files {
		target := cfg.StaticFiles[0].Target + "/" + rel
		path, err := writer.StageFileProjection(ctx, pool, owner, string(journal.Hash([]byte(content))), []byte(content))
		if err != nil {
			t.Fatal(err)
		}
		run("exec", "workload", "--", "mkdir", "-p", filepath.Dir(target))
		run("config", "device", "add", "workload", "mapping-fixture", "disk", "pool="+pool, "source="+path, "path="+target, "readonly=true", "required=true")
		// A disposable consumer reads the projected file and checks its expected fields.
		output := run("exec", "workload", "--", "sh", "-c", `grep -q '"kind": "Route"' "$1" && grep -q '"name": "example"' "$1" && grep -q '"destination": "synthetic-target"' "$1" && echo loaded`, "sh", target)
		if strings.TrimSpace(output) != "loaded" {
			t.Fatalf("consumer did not load expected route: %s", output)
		}
		run("config", "device", "remove", "workload", "mapping-fixture")
	}
}
