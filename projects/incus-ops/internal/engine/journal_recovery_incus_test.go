package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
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

func TestJournalRecoveryOnIncus(t *testing.T) {
	dir := os.Getenv("INCUS_PRUNE_FIXTURE_DIR")
	if dir == "" {
		t.Skip("requires the isolated Incus 7.7 CI fixture")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()

	const project, pool, name, volume = "journal-recovery", "journal-recovery-fixture", "recovery-fixture", "recovery-data"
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
	run("project", "create", project, "-c", "features.images=true", "-c", "features.storage.volumes=true")
	run("storage", "create", pool, "dir")
	run("storage", "volume", "create", pool, volume, "--project", project)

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
	binding := journal.Binding{Controller: uuid.New(), Server: uuid.New(), Source: uuid.New()}
	journalPath := filepath.Join(t.TempDir(), "journal")
	store, err := journal.Initialize(ctx, journalPath, binding)
	if err != nil {
		t.Fatal(err)
	}
	digests := strings.Fields(read("prune-digests"))
	if len(digests) < 1 || digests[0] == "" {
		t.Fatal("fixture requires a pinned workload image")
	}
	registry := os.Getenv("INCUS_PRUNE_FIXTURE_REGISTRY")
	snapshot := func() manifest.Set {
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
				text = strings.Replace(text, "spec:\n", "spec:\n  prune: false\n", 1)
			}
			inputs = append(inputs, strings.NewReader(text))
		}
		inputs = append(inputs, strings.NewReader(fmt.Sprintf(`{
apiVersion: %q, kind: "Instance", metadata: {name: %q},
spec: {rootLifecycle: "Persistent", powerState: "Running", updatePolicy: "Manual", deletionPolicy: "Retain",
  incus: {
    type: "container", profiles: [],
    config: {boot.autostart: "false", "limits.cpu": "1"},
    source: {type: "image", protocol: "oci", server: %q, alias: %q},
    devices: {
      root: {type: "disk", path: "/", pool: %q},
      data: {type: "disk", path: "/data", pool: %q, source: %q}
    }
  }
}`, manifest.LifecycleVersion, name, registry, "fixture/app@"+digests[0], pool, pool, volume)))
		inputs = append(inputs, strings.NewReader(fmt.Sprintf(
			`{apiVersion: "incus-ops.io/v1alpha1", kind: "StorageVolume", metadata: {name: %q}, spec: {pool: %q, incus: {contentType: "filesystem"}}}`,
			volume, pool)))
		set, err := manifest.Decode(project, inputs...)
		if err != nil {
			t.Fatal(err)
		}
		return set
	}
	desired := snapshot()
	active, err := store.ActivateDesiredSnapshot(ctx, journal.Revision{}, strings.Repeat("a", 40), desired, nil)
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
	var app manifest.Instance
	var vol manifest.StorageVolume
	for _, item := range desired.Instances {
		if item.Metadata.Name == name {
			app = item
		}
	}
	for _, item := range desired.StorageVolumes {
		if item.Metadata.Name == volume {
			vol = item
		}
	}
	if app.Metadata.Name == "" || vol.Metadata.Name == "" {
		t.Fatal("recovery fixture resources missing from snapshot")
	}
	if err := applier.Volume(ctx, vol, active); err != nil {
		t.Fatal(err)
	}
	if err := applier.Instance(ctx, app, active); err != nil {
		t.Fatal(err)
	}
	live, _, err := native.GetInstance(ctx, name)
	if err != nil || live == nil || live.StatusCode != api.Running {
		t.Fatalf("workload did not converge: %v", err)
	}
	liveVol, _, err := native.GetCustomVolume(ctx, pool, volume)
	if err != nil || liveVol == nil {
		t.Fatalf("volume missing: %v", err)
	}
	instanceKey := manifest.Identity{Kind: manifest.InstanceKind, Project: project, Name: name}
	volumeKey := manifest.Identity{Kind: manifest.StorageVolumeKind, Project: project, Pool: pool, Name: volume}
	beforeInst, err := store.Get(ctx, instanceKey)
	if err != nil || beforeInst.Applied == nil {
		t.Fatalf("instance ownership missing before recovery: %v", err)
	}
	beforeVol, err := store.Get(ctx, volumeKey)
	if err != nil || beforeVol.Applied == nil {
		t.Fatalf("volume ownership missing before recovery: %v", err)
	}
	originalInst, originalVol := beforeInst.Applied.Marker.Resource, beforeVol.Applied.Marker.Resource
	payload := filepath.Join(t.TempDir(), "payload")
	if err := os.WriteFile(payload, []byte("journal-recovery-fixture"), 0644); err != nil {
		t.Fatal(err)
	}
	run("file", "push", payload, name+"/data/payload", "--project", project)
	nativeUUID := live.Config["volatile.uuid"]
	baseImage := live.Config["volatile.base_image"]
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(journalPath); err != nil {
		t.Fatal(err)
	}
	store, err = journal.Initialize(ctx, journalPath, binding)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	active, err = store.ActivateDesiredSnapshot(ctx, journal.Revision{}, strings.Repeat("a", 40), desired, nil)
	if err != nil {
		t.Fatal(err)
	}
	recoverer, err := reconcile.New(native, store, guard, reconcile.Options{})
	if err != nil {
		t.Fatal(err)
	}
	targets := []reconcile.RecoveryTarget{
		{Key: instanceKey, Instance: &app},
		{Key: volumeKey, Volume: &vol},
	}
	plan, err := recoverer.ApplyJournalRecovery(ctx, targets, active, nil)
	if !errors.Is(err, reconcile.ErrJournalRecoveryApproval) || plan.Recoverable != 2 {
		t.Fatalf("expected recoverable plan for marked instance+volume: %+v, %v", plan, err)
	}
	if _, err := recoverer.ApplyJournalRecovery(ctx, targets, active, []journal.Digest{plan.Approval}); err != nil {
		t.Fatal(err)
	}
	afterInst, err := store.Get(ctx, instanceKey)
	if err != nil || afterInst.Applied == nil || afterInst.Applied.Marker.Resource != originalInst {
		t.Fatalf("instance resource id not recovered: %+v, %v", afterInst.Applied, err)
	}
	afterVol, err := store.Get(ctx, volumeKey)
	if err != nil || afterVol.Applied == nil || afterVol.Applied.Marker.Resource != originalVol {
		t.Fatalf("volume resource id not recovered: %+v, %v", afterVol.Applied, err)
	}
	live, _, err = native.GetInstance(ctx, name)
	if err != nil || live == nil || live.Config["volatile.uuid"] != nativeUUID || live.Config["volatile.base_image"] != baseImage {
		t.Fatalf("recovery mutated the native instance: %v", err)
	}
	applier, err = reconcile.New(native, store, guard, reconcile.Options{AllowPower: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := applier.Volume(ctx, vol, active); err != nil {
		t.Fatal(err)
	}
	if err := applier.Instance(ctx, app, active); err != nil {
		t.Fatal(err)
	}
	live, _, err = native.GetInstance(ctx, name)
	if err != nil || live == nil || live.StatusCode != api.Running || live.Config["volatile.uuid"] != nativeUUID {
		t.Fatalf("normal reconcile recreated the instance: %v", err)
	}
	readback := filepath.Join(t.TempDir(), "verified")
	run("file", "pull", name+"/data/payload", readback, "--project", project)
	got, err := os.ReadFile(readback)
	if err != nil || string(got) != "journal-recovery-fixture" {
		t.Fatalf("recovery/reconcile changed volume data: %q, %v", got, err)
	}

	drifted := app
	cfg := map[string]string{"boot.autostart": "false", "limits.cpu": "9"}
	if app.Spec.Incus.Config != nil {
		for k, v := range *app.Spec.Incus.Config {
			cfg[k] = v
		}
	}
	cfg["limits.cpu"] = "9"
	drifted.Spec.Incus.Config = &cfg
	driftPlan, err := recoverer.PlanJournalRecovery(ctx, []reconcile.RecoveryTarget{{Key: instanceKey, Instance: &drifted}}, active)
	if err != nil || driftPlan.Recoverable != 0 {
		t.Fatalf("desired drift must not stay recoverable: %+v, %v", driftPlan, err)
	}
	run("config", "set", name, "user.incus-ops.owner="+uuid.New().String(), "--project", project)
	foreignLive, err := recoverer.PlanJournalRecovery(ctx, targets[:1], active)
	if err != nil || foreignLive.Recoverable != 0 {
		t.Fatalf("foreign marker silently managed: %+v, %v", foreignLive, err)
	}
}
