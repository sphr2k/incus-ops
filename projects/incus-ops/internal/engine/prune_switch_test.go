package engine

import (
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cosi-project/runtime/pkg/resource/typed"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/incusapi/clusterfake"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/observer"
	"github.com/sphr2k/incus-ops/internal/reconcile"
)

// TestRemovedVolumePruneFollowsSwitchAndRevision drives workQueue.prune for a
// removed Delete volume through the global switch, source freshness, revision
// and redeclaration gates. Clusterfake serves neither the volume DELETE nor the
// snapshot listing that precedes it, so the case that passes every gate stops
// at that preflight. The deletion itself is covered by reconcile's volume prune
// tests and the Incus fixture.
func TestRemovedVolumePruneFollowsSwitchAndRevision(t *testing.T) {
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
	store, err := journal.InitializeCluster(ctx, filepath.Join(t.TempDir(), "journal"),
		journal.Binding{Controller: controller, Server: uuid.New(), Source: uuid.New()}, []manifest.MemberEnrollment{member})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	// The keeper keeps every declared set non-empty; the removed volume is the
	// only Delete object.
	const volumeDoc = `apiVersion: incus-ops.io/v1alpha3
kind: StorageVolume
metadata: {name: cached-data}
spec: {pool: local, deletionPolicy: Delete, placement: {member: node-a}}
`
	const keeperDoc = `apiVersion: incus-ops.io/v1alpha3
kind: StorageVolume
metadata: {name: keeper}
spec: {pool: local, deletionPolicy: Retain, placement: {member: node-a}}
`
	pruneSet := func(t *testing.T, docs ...string) manifest.Set {
		t.Helper()
		inputs := make([]io.Reader, 0, len(docs))
		for _, doc := range docs {
			inputs = append(inputs, strings.NewReader(doc))
		}
		// Placement is only valid in cluster mode, as the source decodes it.
		set, err := manifest.DecodeCluster("lab", []string{member.Name}, inputs...)
		if err != nil {
			t.Fatal(err)
		}
		return set
	}
	compiler := &sourceController{project: "lab", pools: []string{"local"}, members: []manifest.MemberEnrollment{member}}
	// The switch is set on the compiled graph. PruneEnabled needs a v1alpha3
	// IncusOps with management roles, which this fixture does not compile.
	source := func(t *testing.T, rev journal.Revision, fresh bool, set manifest.Set, prune bool) sourceSpec {
		t.Helper()
		g, err := compiler.compile(set)
		if err != nil {
			t.Fatal(err)
		}
		g.prune = prune
		return sourceSpec{Revision: rev, Fresh: fresh, graph: g}
	}

	key := manifest.Identity{Kind: manifest.StorageVolumeKind, Project: "lab", Pool: "local", Name: "cached-data", Member: member.ID.String()}
	withVolume := pruneSet(t, volumeDoc, keeperDoc)
	withoutVolume := pruneSet(t, keeperDoc)
	revA, err := store.ActivateIncludedSnapshot(ctx, journal.Revision{}, strings.Repeat("a", 40), withVolume, nil)
	if err != nil {
		t.Fatal(err)
	}
	created := source(t, revA, true, withVolume, false)
	n, ok := created.graph.nodes[nativeID(key)]
	if !ok {
		t.Fatal("volume is absent from the graph")
	}
	pool := observer.Scope{Kind: observer.VolumeType, Project: "lab", Pool: "local"}
	scopes := []observer.Scope{n.observation().Scope}
	if pool != scopes[0] {
		scopes = append(scopes, pool)
	}
	q := newWorkQueue(cfg, state.WrapCore(inmem.NewState()), store, writer, members)
	if err := q.buildAppliers(cfg, reconcile.Options{AllowPower: true}); err != nil {
		t.Fatal(err)
	}
	// stage gives the queue a new source and covers every scope the gates read.
	stage := func(t *testing.T, spec sourceSpec) {
		t.Helper()
		st := state.WrapCore(inmem.NewState())
		if err := st.Create(ctx, typed.NewResource[sourceSpec, sourceExtension](metadata(sourceType, sourceID), spec)); err != nil {
			t.Fatal(err)
		}
		for _, scope := range scopes {
			if err := st.Create(ctx, observer.NewCoverage(observer.CoverageSpec{Scope: scope, Connected: true, Complete: true})); err != nil {
				t.Fatal(err)
			}
		}
		q.st = st
	}
	// attempts drains the native requests and counts the ones that would
	// delete the volume or start its deletion preflight.
	attempts := func() (deletes, preflights int) {
		for _, request := range cluster.Requests() {
			switch {
			case request.Method == http.MethodDelete:
				deletes++
			case request.Method == http.MethodGet && strings.HasSuffix(request.Path, "/snapshots"):
				preflights++
			}
		}
		return deletes, preflights
	}
	kept := func(t *testing.T) {
		t.Helper()
		if deletes, preflights := attempts(); deletes != 0 || preflights != 0 {
			t.Fatalf("native deletion was attempted: %d DELETE, %d preflight", deletes, preflights)
		}
		if _, found := cluster.Volume(member.Name, "local", "cached-data"); !found {
			t.Fatal("removed volume was deleted")
		}
	}

	stage(t, created)
	if result := q.handleNode(ctx, reconcileTarget{id: nativeID(key), node: n}, created); result.err != nil || !result.status.Ready {
		t.Fatalf("volume creation: %+v", result)
	}
	entry, err := store.Get(ctx, key)
	if err != nil || entry.Applied == nil {
		t.Fatalf("creation did not record ownership: %v", err)
	}
	if config, found := cluster.Volume(member.Name, "local", "cached-data"); !found || config["user.incus-ops.deletion-policy"] != "Delete" {
		t.Fatalf("declared Delete volume was not created with its key: found=%t config=%v", found, config)
	}
	attempts()

	revB := journal.Revision{Commit: strings.Repeat("b", 40), Generation: revA.Generation + 1}
	revC := journal.Revision{Commit: strings.Repeat("c", 40), Generation: revA.Generation + 2}

	t.Run("switch off retains the removed volume", func(t *testing.T) {
		stage(t, source(t, revB, true, withoutVolume, false))
		if handled, err := q.prune(ctx, entry, revB); handled || err != nil {
			t.Fatalf("prune with the switch off: handled=%t err=%v", handled, err)
		}
		kept(t)
	})

	t.Run("source that is not fresh deletes nothing", func(t *testing.T) {
		stage(t, source(t, revB, false, withoutVolume, true))
		if handled, err := q.prune(ctx, entry, revB); !handled || !errors.Is(err, reconcile.ErrGuard) {
			t.Fatalf("prune from a stale source: handled=%t err=%v", handled, err)
		}
		kept(t)
	})

	t.Run("revision that differs from the source deletes nothing", func(t *testing.T) {
		stage(t, source(t, revC, true, withoutVolume, true))
		if handled, err := q.prune(ctx, entry, revB); !handled || !errors.Is(err, reconcile.ErrGuard) {
			t.Fatalf("prune for a revision the source does not hold: handled=%t err=%v", handled, err)
		}
		kept(t)
	})

	t.Run("redeclared volume is not pruned", func(t *testing.T) {
		stage(t, source(t, revC, true, withVolume, true))
		if handled, err := q.prune(ctx, entry, revC); !handled || !errors.Is(err, reconcile.ErrGuard) {
			t.Fatalf("prune of a redeclared volume: handled=%t err=%v", handled, err)
		}
		kept(t)
	})

	t.Run("switch on in a later revision reaches the deletion preflight", func(t *testing.T) {
		// Eligibility is recomputed from the observed key and this revision,
		// so the object that was retained before now enters the deletion path.
		revD, err := store.ActivateIncludedSnapshot(ctx, revA, strings.Repeat("d", 40), withoutVolume, nil)
		if err != nil {
			t.Fatal(err)
		}
		stage(t, source(t, revD, true, withoutVolume, true))
		handled, err := q.prune(ctx, entry, revD)
		// Clusterfake does not serve the snapshot listing, so the preflight
		// fails and PruneVolume reports ErrUnsupported. That is accepted only
		// when the listing was requested: a gate that refused earlier sends
		// no preflight request.
		if !handled || err == nil || errors.Is(err, reconcile.ErrGuard) {
			t.Fatalf("prune with the switch on: handled=%t err=%v, want the volume's own deletion preflight", handled, err)
		}
		if deletes, preflights := attempts(); deletes != 0 || preflights == 0 {
			t.Fatalf("preflight not reached: %d DELETE, %d preflight, err=%v", deletes, preflights, err)
		}
		if _, found := cluster.Volume(member.Name, "local", "cached-data"); !found {
			t.Fatal("clusterfake volume vanished before its deletion was served")
		}
	})
}
