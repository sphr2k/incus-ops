package engine

import (
	"context"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/resource/typed"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/brokercontrol"
	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/observer"
	"github.com/sphr2k/incus-ops/internal/policy"
	"github.com/sphr2k/incus-ops/internal/reconcile"
)

// This fixture runs only against the disposable pinned Incus CI server.
func TestVolumeLifecycleOnIncus(t *testing.T) {
	dir := os.Getenv("INCUS_VOLUME_FIXTURE_TLS")
	if dir == "" {
		t.Skip("requires the isolated Incus 7.7 CI fixture")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	read := func(name string) string {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	const project = "default"
	client, err := incusapi.Connect(ctx, incusapi.Config{
		Endpoint: "https://127.0.0.1:8443", Project: project,
		ServerCertPEM: read("server.crt"), ClientCertPEM: read("client.crt"), ClientKeyPEM: read("client.key"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	native, err := incusapi.NewWriter(client)
	if err != nil {
		t.Fatal(err)
	}
	if !client.AuthoritativeInventory(ctx) {
		t.Fatal("fixture certificate does not have authoritative inventory")
	}

	const pool = "volume-lifecycle-fixture"
	run := func(args ...string) {
		t.Helper()
		output, err := exec.CommandContext(ctx, "sudo", append([]string{"incus"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("Incus fixture command %v failed: %v\n%s", args, err, output)
		}
	}
	run("storage", "create", pool, "dir")
	run("storage", "volume", "create", pool, "fixture-data")
	run("storage", "volume", "create", pool, "ops-legacy-fixture")

	t.Run("scrape discovery over native volume SFTP", func(t *testing.T) {
		const consumer = "workload"
		owner := uuid.New()
		publish := func(data string, create bool) {
			t.Helper()
			if err := native.PublishScrapeDiscovery(ctx, pool, owner, consumer, []byte(data), create); err != nil {
				t.Fatal(err)
			}
		}
		publish("[]", true)
		if err := native.VerifyScrapeDiscoveryVolume(ctx, pool, uuid.New(), consumer); err == nil {
			t.Fatal("foreign owner accepted")
		}
		run("config", "device", "add", consumer, "fixture-discovery", "disk",
			"pool="+pool, "source="+manifest.ScrapeDiscoveryVolume(consumer),
			"path="+manifest.ScrapeDiscoveryMount, "readonly=true")
		targets := manifest.ScrapeDiscoveryMount + "/" + manifest.ScrapeDiscoveryFilename
		check := func(expected string) {
			t.Helper()
			output, err := exec.CommandContext(ctx, "sudo", "incus", "exec", consumer,
				"--user", "65532", "--group", "65532", "--", "cat", targets).CombinedOutput()
			if err != nil || string(output) != expected {
				t.Fatalf("mounted discovery file = %q, err = %v", output, err)
			}
		}
		check("[]")
		group := `[{"targets":["192.0.2.1:9100"],"labels":{"job":"fixture"}}]`
		publish(group, false)
		check(group)
		publish("[]", false)
		check("[]")
		if err := exec.CommandContext(ctx, "sudo", "incus", "exec", consumer, "--", "touch",
			manifest.ScrapeDiscoveryMount+"/write-probe").Run(); err == nil {
			t.Fatal("consumer wrote into its read-only discovery volume")
		}
		run("exec", consumer, "--", "test", "!", "-e", "/ops-broker-control")
		run("exec", "broker", "--", "test", "!", "-e", manifest.ScrapeDiscoveryMount)
	})

	t.Run("finalized instance disappears from deployment status", func(t *testing.T) {
		set, err := manifest.Decode(project, strings.NewReader(sample))
		if err != nil {
			t.Fatal(err)
		}
		store, old := openTestJournalWithActive(t, strings.Repeat("a", 40), set)
		key := manifest.Identity{Kind: manifest.InstanceKind, Project: project, Name: "finalize-retired-fixture"}
		req := journal.Request{Key: key, Revision: old, Action: journal.Create, Lifecycle: journal.Persistent,
			DesiredHash: journal.Hash([]byte("desired")), Postcondition: journal.Hash([]byte("native"))}
		intent, err := store.Prepare(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Submit(ctx, key, intent.ID, func(context.Context, journal.Intent) (uuid.UUID, error) { return uuid.New(), nil }); err != nil {
			t.Fatal(err)
		}
		if err := store.VerifyNative(ctx, key, intent.ID, intent.Marker, intent.Postcondition, uuid.NewString()); err != nil {
			t.Fatal(err)
		}
		if err := store.Commit(ctx, key, intent.ID); err != nil {
			t.Fatal(err)
		}
		rev, err := store.ActivateDesiredSnapshot(ctx, old, strings.Repeat("b", 40), set, nil)
		if err != nil {
			t.Fatal(err)
		}
		desired, err := compileGraph(set, project, []string{"local"}, reconcile.LaunchConfig{})
		if err != nil {
			t.Fatal(err)
		}
		active := sourceSpec{Fresh: true, Revision: rev, graph: desired}
		st := state.WrapCore(inmem.NewState())
		if err := st.Create(ctx, typed.NewResource[sourceSpec, sourceExtension](metadata(sourceType, sourceID), active)); err != nil {
			t.Fatal(err)
		}
		if err := st.Create(ctx, observer.NewCoverage(observer.CoverageSpec{Scope: observation(key).Scope, Connected: true, Complete: true})); err != nil {
			t.Fatal(err)
		}
		q := &workQueue{st: st, store: store, native: native, apply: true, project: project}
		publisher := &statusPublisher{runtime: &Runtime{client: client, st: st}, queue: q, project: project}
		checkView := func(wantOld bool) {
			t.Helper()
			view, err := store.Readback(ctx)
			if err != nil {
				t.Fatal(err)
			}
			byKey := make(map[manifest.Identity]journal.Entry)
			for _, entry := range view.Entries {
				byKey[entry.Key] = entry
			}
			resources, _ := publisher.resources(ctx, active, set, byKey, nil, nil, nil)
			var oldVisible, desiredVisible bool
			for _, item := range resources {
				oldVisible = oldVisible || item.Name == key.Name
				desiredVisible = desiredVisible || (item.Name == "workload" && item.Accepted)
			}
			if oldVisible != wantOld || !desiredVisible || (len(view.Entries) != 0) != wantOld {
				t.Fatalf("journal/status mismatch: old=%t desired=%t entries=%d", oldVisible, desiredVisible, len(view.Entries))
			}
		}
		checkView(true)
		for range 2 {
			if retained, err := q.retain(ctx, nativeID(key), rev); err != nil || retained {
				t.Fatalf("finalization: retained=%t, %v", retained, err)
			}
		}
		checkView(false)
	})

	path := filepath.Join(t.TempDir(), "journal")
	binding := journal.Binding{Controller: uuid.New(), Server: uuid.New(), Source: uuid.New()}
	store, err := journal.Initialize(ctx, path, binding)
	if err != nil {
		t.Fatal(err)
	}
	keys := []manifest.Identity{
		{Kind: manifest.InstanceKind, Project: project, Name: "retired-submitted"},
		{Kind: manifest.StorageVolumeKind, Project: project, Pool: pool, Name: "retired-uncertain"},
	}
	old, err := store.ActivateSnapshotWithBindings(ctx, journal.Revision{}, strings.Repeat("a", 40), 1, keys[:1])
	if err != nil {
		t.Fatal(err)
	}
	epoch := uuid.New()
	grant := ownedPolicyGrant(t, store, old, keys[0])
	initial, err := store.PreparePolicy(ctx, old, epoch, []policy.Binding{grant})
	if err != nil {
		t.Fatal(err)
	}
	initialPolicy, err := policy.DecodeBundle(initial.Data)
	if err != nil || len(initialPolicy.Bundle.Bindings) != 1 {
		t.Fatalf("expected the initial binding: %v", err)
	}
	launch := journal.Launch{ResourceID: grant.ResourceID, BindingID: initialPolicy.Bundle.Bindings[0].ID,
		Generation: initial.Revision.Generation, Contract: journal.Hash([]byte("contract")), Origin: journal.Hash([]byte("origin"))}
	if err := store.RecordLaunch(ctx, keys[0], old, initial.Revision, launch); err != nil {
		t.Fatal(err)
	}
	bound, err := store.Get(ctx, keys[0])
	if err != nil {
		t.Fatal(err)
	}
	for i, key := range keys {
		request := journal.Request{Key: key, Revision: old, Action: journal.Create,
			Lifecycle: journal.Persistent, DesiredHash: journal.Hash([]byte("desired")), Postcondition: journal.Hash([]byte("native"))}
		if i == 0 {
			request.Action = journal.Update
			request.Lifecycle = bound.Applied.Lifecycle
			request.Live = journal.Live{Present: true, Marker: bound.Applied.Marker, Fingerprint: journal.Hash([]byte("etag"))}
		}
		intent, err := store.Prepare(ctx, request)
		if err != nil {
			t.Fatal(err)
		}
		err = store.Submit(ctx, key, intent.ID, func(context.Context, journal.Intent) (uuid.UUID, error) {
			if i == 0 {
				return uuid.New(), nil // Incus no longer advertises the old operation.
			}
			return uuid.Nil, errors.New("fixture disconnected before operation readback")
		})
		if i == 0 && err != nil || i == 1 && !errors.Is(err, journal.ErrUncertain) {
			t.Fatalf("unexpected submission result: %v", err)
		}
	}
	rev, err := store.Activate(ctx, old, strings.Repeat("b", 40))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = journal.Open(ctx, path, binding)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	stage := func(content string) string {
		t.Helper()
		name, err := native.StageFileProjection(ctx, pool, binding.Controller, string(journal.Hash([]byte(content))), []byte(content))
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSuffix(name, "/content")
	}
	obsolete := stage("old")
	desired := stage("new")
	attached := stage("attached")
	snapshot := stage("snapshot")
	run("config", "device", "add", "workload", "fixture-projection", "disk",
		"pool="+pool, "source="+attached+"/content", "path=/fixture-projection", "readonly=true")
	run("config", "device", "add", "workload", "fixture-update", "disk",
		"pool="+pool, "source="+obsolete+"/content", "path=/fixture-update", "readonly=true")
	run("storage", "volume", "snapshot", "create", pool, snapshot, "keep")

	active := sourceSpec{Fresh: true, Revision: rev, graph: &graph{nodes: map[resource.ID]node{
		"fixture": {files: []desiredFile{{content: "new"}}, filePool: pool},
	}}}
	st := state.WrapCore(inmem.NewState())
	source := typed.NewResource[sourceSpec, sourceExtension](metadata(sourceType, sourceID), active)
	if err := st.Create(ctx, source); err != nil {
		t.Fatal(err)
	}
	for _, key := range keys {
		scope := observation(key).Scope
		if err := st.Create(ctx, observer.NewCoverage(observer.CoverageSpec{Scope: scope, Connected: true, Complete: true})); err != nil {
			t.Fatal(err)
		}
	}
	q := workQueue{st: st, store: store, native: native, apply: true, project: project, controller: binding.Controller, filePools: []string{pool}}
	if status, err := q.collectFiles(ctx, active); err != nil || status.Reason != "recovery_required" {
		t.Fatalf("collection crossed unresolved recovery: %+v, %v", status, err)
	}
	pending, err := store.Get(ctx, keys[0])
	if err != nil {
		t.Fatal(err)
	}
	if settled, err := q.settleRetired(ctx, pending, rev); !errors.Is(err, errBinding) || settled {
		t.Fatalf("settled without a broker acknowledgment: %t, %v", settled, err)
	}
	revoked, err := store.PreparePolicy(ctx, rev, epoch, nil)
	if err != nil {
		t.Fatal(err)
	}
	session := uuid.New()
	hub := brokercontrol.NewStatusHub(session)
	now := time.Now()
	hub.Publish(session, revoked.Revision,
		policy.Ack{Version: policy.Version, Revision: revoked.Revision, Ready: []string{}, RefreshedAt: now},
		policy.RefreshReport{Revision: revoked.Revision, Session: session, RefreshedAt: now,
			Results: map[string]policy.RefreshResult{}}, nil, now)
	q.launch = &boundLauncher{native: native, rpc: startTestBrokerControl(t, testControlDir(t), testBrokerControl{hub: hub}), epoch: epoch}
	for _, key := range keys {
		entry, err := store.Get(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		if settled, err := q.settleRetired(ctx, entry, rev); err != nil || !settled {
			t.Fatalf("retired intent was not settled: %t, %v", settled, err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = journal.Open(ctx, path, binding)
	if err != nil {
		t.Fatal(err)
	}
	q.store = store
	for _, key := range keys {
		entry, err := store.Get(ctx, key)
		if err != nil || entry.Pending != nil || len(entry.RetiredIntents) != 1 || entry.RetiredIntents[0].SettledAt != rev {
			t.Fatalf("terminal history did not survive reopen: %+v, %v", entry, err)
		}
		if key == keys[0] && (entry.Launch == nil || *entry.Launch != launch) {
			t.Fatal("retirement lost the launch record")
		}
	}
	if status, err := q.collectFiles(ctx, active); err != nil || status.Collected != 0 || status.Referenced != 2 {
		t.Fatalf("collection crossed the old mount reference: %+v, %v", status, err)
	}
	run("stop", "workload", "--force")
	run("config", "device", "set", "workload", "fixture-update", "source="+desired+"/content")
	run("start", "workload")
	for _, count := range []int{1, 0} {
		status, err := q.collectFiles(ctx, active)
		if err != nil || status.Collected != count || status.Desired != 1 || status.Referenced != 1 || status.Snapshots != 1 ||
			status.ManagementUnreferenced != 1 || status.Protected != 1 {
			t.Fatalf("unexpected collection result: %+v, %v", status, err)
		}
	}
	if volume, _, err := native.GetCustomVolume(ctx, pool, obsolete); volume != nil || !api.StatusErrorCheck(err, http.StatusNotFound) {
		t.Fatalf("obsolete projection still exists: %v", err)
	}
	for _, name := range []string{desired, attached, snapshot, "fixture-data", "ops-legacy-fixture"} {
		if volume, _, err := native.GetCustomVolume(ctx, pool, name); err != nil || volume == nil {
			t.Fatalf("retained volume %s missing: %v", name, err)
		}
	}
}
