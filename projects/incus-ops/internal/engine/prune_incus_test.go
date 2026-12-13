package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/reconcile"
)

func TestPruneLifecycleOnIncus(t *testing.T) {
	dir := os.Getenv("INCUS_PRUNE_FIXTURE_DIR")
	if dir == "" {
		t.Skip("requires the isolated Incus 7.7 CI fixture")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()

	const project, pool, name = "monitoring", "prune-lifecycle-fixture", "prune-fixture"
	run := func(args ...string) {
		t.Helper()
		out, err := exec.CommandContext(ctx, "sudo", append([]string{"incus"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("Incus fixture command %v failed: %v\n%s", args, err, out)
		}
	}
	read := func(name string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	run("project", "create", project, "-c", "features.images=true", "-c", "features.storage.volumes=true", "-c", "restricted=true", "-c", "restricted.devices.disk=allow")
	run("storage", "create", pool, "dir")
	run("storage", "volume", "create", pool, "prune-data", "--project", project)

	client, err := incusapi.Connect(ctx, incusapi.Config{
		Endpoint: os.Getenv("INCUS_PRUNE_FIXTURE_ENDPOINT"), Project: project,
		ServerCertPEM: read("incus.crt"), ClientCertPEM: read("client.crt"), ClientKeyPEM: read("client.key"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	native, err := incusapi.NewWriter(client)
	if err != nil {
		t.Fatal(err)
	}
	store, err := journal.Initialize(ctx, filepath.Join(t.TempDir(), "journal"),
		journal.Binding{Controller: uuid.New(), Server: uuid.New(), Source: uuid.New()})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	digests := strings.Fields(read("prune-digests"))
	if len(digests) != 2 || digests[0] == digests[1] {
		t.Fatal("fixture requires two pinned workload images")
	}
	registry := os.Getenv("INCUS_PRUNE_FIXTURE_REGISTRY")
	snapshot := func(image string, prune bool) manifest.Set {
		t.Helper()
		const root = "../../examples/monitoring/gitops"
		files, err := filepath.Glob(filepath.Join(root, "*.yaml"))
		if err != nil || len(files) == 0 {
			t.Fatal("management fixture unavailable")
		}
		var inputs []io.Reader
		for _, path := range files {
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			text := string(raw)
			if filepath.Base(path) == "management.yaml" {
				text = strings.Replace(text, manifest.Version, manifest.LifecycleVersion, 1)
				if !prune {
					text = strings.Replace(text, "spec:\n", "spec:\n  prune: false\n", 1)
				}
			}
			inputs = append(inputs, strings.NewReader(text))
		}
		if image != "" {
			inputs = append(inputs, strings.NewReader(fmt.Sprintf(`{
apiVersion: "incus-ops.io/v1alpha3", kind: "Instance", metadata: {name: "prune-fixture"},
spec: {incus: {
  type: "container", profiles: [],
  source: {type: "image", protocol: "oci", server: %q, alias: %q},
  devices: {
    root: {type: "disk", path: "/", pool: "prune-lifecycle-fixture"},
    data: {type: "disk", path: "/data", pool: "prune-lifecycle-fixture", source: "prune-data"}
  }
}}
}`, registry, "fixture/app@"+image)))
		}
		inputs = append(inputs, strings.NewReader(`{apiVersion: "incus-ops.io/v1alpha1", kind: "StorageVolume", metadata: {name: "prune-data"}, spec: {pool: "prune-lifecycle-fixture"}}`))
		set, err := manifest.Decode(project, inputs...)
		if err != nil {
			t.Fatal(err)
		}
		return set
	}
	initial := snapshot(digests[0], true)
	active, err := store.ActivateDesiredSnapshot(ctx, journal.Revision{}, strings.Repeat("a", 40), initial, nil)
	if err != nil {
		t.Fatal(err)
	}
	guard := func(ctx context.Context, _ manifest.Identity, rev journal.Revision) error {
		got, err := store.Active(ctx)
		if err != nil || got != rev {
			return reconcile.ErrGuard
		}
		return nil
	}
	applier, err := reconcile.New(native, store, guard, reconcile.Options{AllowPower: true})
	if err != nil {
		t.Fatal(err)
	}
	app := initial.Instances[len(initial.Instances)-1]
	if err := applier.Instance(ctx, app, active); err != nil {
		t.Fatal(err)
	}
	live, _, err := native.GetInstance(ctx, name)
	if err != nil || live == nil || live.StatusCode != api.Running || live.Config["volatile.uuid"] == "" {
		t.Fatalf("versioned workload did not converge to Running: %v", err)
	}

	identity := live.Config["volatile.uuid"]
	originalImage := live.Config["volatile.base_image"]
	data := filepath.Join(t.TempDir(), "payload")
	if err := os.WriteFile(data, []byte("durable volume fixture"), 0644); err != nil {
		t.Fatal(err)
	}
	run("file", "push", data, name+"/data/payload", "--project", project)

	next := snapshot(digests[1], true)
	active, err = store.ActivateDesiredSnapshot(ctx, active, strings.Repeat("b", 40), next, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := applier.Instance(ctx, next.Instances[len(next.Instances)-1], active); err != nil {
		t.Fatal(err)
	}
	live, _, err = native.GetInstance(ctx, name)
	if err != nil || live == nil || live.StatusCode != api.Running ||
		live.Config["volatile.uuid"] != identity || live.Config["volatile.base_image"] == originalImage {
		t.Fatalf("digest update did not replace the root of the same running instance: %v", err)
	}
	readback := filepath.Join(t.TempDir(), "verified-payload")
	run("file", "pull", name+"/data/payload", readback, "--project", project)
	got, err := os.ReadFile(readback)
	if err != nil || string(got) != "durable volume fixture" {
		t.Fatalf("digest update changed mounted data: %v", err)
	}

	paused, err := store.ActivateDesiredSnapshot(ctx, active, strings.Repeat("c", 40), snapshot("", false), nil)
	if err != nil {
		t.Fatal(err)
	}
	key := manifest.Identity{Kind: manifest.InstanceKind, Project: project, Name: name}
	if _, found, err := store.PruneTarget(ctx, paused, key); found || err != nil {
		t.Fatalf("prune=false authorized deletion: %t, %v", found, err)
	}
	active, err = store.ActivateDesiredSnapshot(ctx, paused, strings.Repeat("d", 40), snapshot("", true), nil)
	if err != nil {
		t.Fatal(err)
	}
	target, found, err := store.PruneTarget(ctx, active, key)
	if !found || err != nil {
		t.Fatalf("accepted removal did not authorize prune: %t, %v", found, err)
	}
	volumes := map[manifest.Identity]bool{{Kind: manifest.StorageVolumeKind, Project: project, Pool: pool, Name: "prune-data"}: true}
	revoke := func() error { return nil }

	run("config", "set", name, "security.protection.delete=true", "--project", project)
	if err := applier.Prune(ctx, target, active, volumes, revoke); !errors.Is(err, reconcile.ErrUnsupported) {
		t.Fatalf("native delete protection returned %v", err)
	}
	run("config", "unset", name, "security.protection.delete", "--project", project)
	replacement := target
	replacement.NativeUUID = uuid.NewString()
	if err := applier.Prune(ctx, replacement, active, volumes, revoke); !errors.Is(err, reconcile.ErrGuard) {
		t.Fatalf("different native UUID returned %v", err)
	}
	if err := applier.Prune(ctx, target, active, volumes, revoke); err != nil && !errors.Is(err, reconcile.ErrRecovery) {
		t.Fatal(err)
	}
	for {
		_, err := applier.Recover(ctx, key, active)
		if err == nil {
			break
		}
		if !errors.Is(err, reconcile.ErrRecovery) {
			t.Fatal(err)
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
	if instance, _, err := native.GetInstance(ctx, name); instance != nil || !api.StatusErrorCheck(err, http.StatusNotFound) {
		t.Fatalf("deleted instance was still present: %v", err)
	}
	if volume, _, err := native.GetCustomVolume(ctx, pool, "prune-data"); err != nil || volume == nil {
		t.Fatalf("retained custom volume was lost: %v", err)
	}
}
