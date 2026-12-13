package engine

import (
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cosi-project/runtime/pkg/resource/typed"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/gitsource"
	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/incusapi/clusterfake"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/observer"
	"github.com/sphr2k/incus-ops/internal/reconcile"
)

func TestOfflineSnapshotReconcilesThroughNativeVolumePath(t *testing.T) {
	ctx := t.Context()
	cluster := clusterfake.New(t, "lab", clusterfake.MemberSpec{Name: "node-a", Architecture: "x86_64"})
	member := manifest.MemberEnrollment{Name: "node-a", ID: cluster.Enrollment("node-a")}
	controller := uuid.New()
	cfg := Config{ControllerID: controller, Apply: true,
		Cluster: &ClusterConfig{StandaloneMember: member.Name, Members: []ClusterMember{
			{Name: member.Name, Enrollment: member.ID, Pools: []string{"local"}},
		}},
		Incus: incusapi.Config{Endpoint: cluster.Endpoint, Project: "lab", ServerCertPEM: cluster.CertPEM,
			ClientCertPEM: cluster.CertPEM, ClientKeyPEM: cluster.KeyPEM},
		Observer: observer.Options{Pools: []string{"local"}},
	}
	r := &Runtime{}
	t.Cleanup(func() { _ = r.Close() })
	writer, members, _, err := r.connect(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	store, err := journal.InitializeCluster(ctx, filepath.Join(dir, "journal"),
		journal.Binding{Controller: controller, Server: uuid.New(), Source: uuid.New()}, []manifest.MemberEnrollment{member})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	repo := t.TempDir()
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_COUNT=0",
			"GIT_AUTHOR_NAME=Fixture", "GIT_AUTHOR_EMAIL=fixture@example.test",
			"GIT_COMMITTER_NAME=Fixture", "GIT_COMMITTER_EMAIL=fixture@example.test")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	write := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, path), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		runGit("add", path)
	}
	runGit("init", "--initial-branch=main", "--object-format=sha1")
	const resources = `
apiVersion: incus-ops.io/v1alpha1
kind: StorageVolume
metadata: {name: cached-data}
spec: {pool: local, placement: {member: node-a}}
---
apiVersion: incus-ops.io/v1alpha1
kind: Configuration
metadata: {name: cached-config}
spec:
  env:
    SETTINGS: {valueFrom: {gitPath: assets/settings.txt}}
`
	for _, sub := range []string{"manifests", "assets"} {
		if err := os.Mkdir(filepath.Join(repo, sub), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	write("manifests/resources.yaml", strings.Replace(resources, "cached-data", "old-data", 1))
	write("assets/settings.txt", "a")
	runGit("commit", "-m", "A")
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	backend := cgi.Handler{Path: gitPath, Args: []string{"http-backend"}, Env: []string{
		"GIT_PROJECT_ROOT=" + repo, "GIT_HTTP_EXPORT_ALL=1", "GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_CONFIG_NOSYSTEM=1", "PATH=" + os.Getenv("PATH"),
	}}
	var offline atomic.Bool
	git := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if offline.Load() {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		backend.ServeHTTP(w, req)
	}))
	t.Cleanup(git.Close)
	ca := filepath.Join(dir, "git-ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: git.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	gitCfg := gitsource.Config{
		URL: git.URL + "/.git", CAFile: ca, Ref: "refs/heads/main", Path: "manifests",
		Project: "lab", ClusterMembers: []string{member.Name}, CacheOwner: controller.String(),
		CachePath: filepath.Join(dir, "snapshot"), Timeout: 5 * time.Second,
	}
	discovery, err := gitsource.New(ctx, gitCfg)
	if err != nil {
		t.Fatal(err)
	}
	initialDiscovery := discovery
	t.Cleanup(func() { _ = initialDiscovery.Close() })
	first, err := discovery.Poll(ctx)
	if err != nil || !first.Fresh {
		t.Fatalf("fetch A: %v", err)
	}
	set, err := first.Snapshot.Manifests()
	if err != nil {
		t.Fatal(err)
	}
	rev, err := store.ActivateIncludedSnapshot(ctx, journal.Revision{}, first.Snapshot.Revision, set, nil)
	if err != nil {
		t.Fatal(err)
	}

	cluster.SetOffline(member.Name, true)
	write("manifests/resources.yaml", resources)
	write("assets/settings.txt", "b")
	runGit("commit", "-m", "B")
	b := runGit("rev-parse", "HEAD")
	// Run the same discovery loop used during first Incus connection retries.
	stop := prefetchUntilConnected(ctx, discovery, 10*time.Millisecond)
	deadline := time.Now().Add(10 * time.Second)
	for {
		data, err := os.ReadFile(gitCfg.CachePath)
		if err == nil && strings.Contains(string(data), b) {
			break
		}
		if time.Now().After(deadline) {
			stop()
			t.Fatal("Git did not persist B during the Incus outage")
		}
		time.Sleep(10 * time.Millisecond)
	}
	stop()
	if err := discovery.Close(); err != nil {
		t.Fatal(err)
	}
	offline.Store(true)
	discovery, err = gitsource.New(ctx, gitCfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = discovery.Close() })
	cluster.SetOffline(member.Name, false)
	source := &sourceController{cacheEnabled: true, git: discovery, store: store, project: "lab", pools: []string{"local"},
		members: []manifest.MemberEnrollment{member}}
	active, err := source.restore(ctx)
	if err != nil {
		t.Fatal(err)
	}
	st := state.WrapCore(inmem.NewState())
	active = source.poll(ctx, &recordingModifier{st: st}, nil, active, "")
	if active.Fresh || !active.usable() || active.Revision.Commit != b || active.Revision.Generation != rev.Generation+1 {
		t.Fatalf("cached revision became unusable or gained current Git authority: %+v", active)
	}
	rev = active.Revision
	_, raw, err := store.ActiveSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	set, err = store.DecodeSnapshot(raw)
	if err != nil || string(set.Assets["assets/settings.txt"].Data) != "b" {
		t.Fatalf("B's referenced file was not activated from the cache: %v", err)
	}
	if err := st.Create(ctx, typed.NewResource[sourceSpec, sourceExtension](metadata(sourceType, sourceID), active)); err != nil {
		t.Fatal(err)
	}
	key := manifest.Identity{Kind: manifest.StorageVolumeKind, Project: "lab", Pool: "local", Name: "cached-data", Member: member.ID.String()}
	n, ok := active.graph.nodes[nativeID(key)]
	if !ok {
		t.Fatal("cached volume is absent from the active graph")
	}
	if err := st.Create(ctx, observer.NewCoverage(observer.CoverageSpec{Scope: n.observation().Scope, Connected: true, Complete: true})); err != nil {
		t.Fatal(err)
	}
	q := newWorkQueue(cfg, st, store, writer, members)
	if err := q.buildAppliers(cfg, reconcile.Options{}); err != nil {
		t.Fatal(err)
	}
	result := q.handleNode(ctx, reconcileTarget{id: nativeID(key), node: n}, active)
	if result.err != nil || !result.status.Ready {
		t.Fatalf("cached volume reconciliation: %+v", result)
	}
	if _, found := cluster.Volume(member.Name, key.Pool, key.Name); !found {
		t.Fatal("native API did not create the cached volume")
	}
	if err := q.pruneGuard(ctx, key, rev); !errors.Is(err, reconcile.ErrGuard) {
		t.Fatalf("offline source authorized prune: %v", err)
	}
}

func TestPartialSourceRetirementEvidence(t *testing.T) {
	bad := manifest.Identity{Kind: manifest.InstanceKind, Project: "lab", Name: "invalid"}
	other := manifest.Identity{Kind: manifest.InstanceKind, Project: "lab", Name: "removed"}
	active := sourceSpec{Fresh: true, graph: &graph{inclusion: manifest.Inclusion{Invalid: []manifest.Identity{bad}}}}
	if active.mayRetire(bad) || !active.mayRetire(other) {
		t.Fatal("known invalid identity did not protect only that identity")
	}
	active.graph.inclusion.Unknown = true
	if active.mayRetire(other) || !active.usable() {
		t.Fatal("unknown identity must pause retirement while allowing valid declarations")
	}
}
