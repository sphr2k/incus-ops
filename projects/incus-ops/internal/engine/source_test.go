package engine

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cosi-project/runtime/pkg/resource/typed"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/observer"
	"github.com/sphr2k/incus-ops/internal/reconcile"
)

func TestRestoredSnapshotRemainsUnverified(t *testing.T) {
	ctx := t.Context()
	file := filepath.Join(t.TempDir(), "journal")
	binding := journal.Binding{Controller: uuid.New(), Server: uuid.New(), Source: uuid.New()}
	store, err := journal.Initialize(ctx, file, binding)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	set, err := manifest.Decode("test", strings.NewReader(sample))
	if err != nil {
		t.Fatal(err)
	}
	revision, err := store.ActivateDesiredSnapshot(ctx, journal.Revision{}, strings.Repeat("a", 40), set, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := journal.Open(ctx, file, binding)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	controller := &sourceController{store: reopened, project: "test", pools: []string{"local"}}
	restored, err := controller.restore(ctx)
	if err != nil || restored.Revision != revision || restored.Fresh || restored.graph == nil || len(restored.graph.nodes) != 2 {
		t.Fatalf("expected a stale but complete recovered desired graph: %+v, %v", restored, err)
	}

	st := state.WrapCore(inmem.NewState())
	source := typed.NewResource[sourceSpec, sourceExtension](
		metadata(sourceType, sourceID), restored,
	)
	if err := st.Create(ctx, source); err != nil {
		t.Fatal(err)
	}
	q := workQueue{st: st, store: reopened, apply: true, project: "test"}
	volume := manifest.Identity{Kind: manifest.StorageVolumeKind, Project: "test", Pool: "local", Name: "data"}
	instance := manifest.Identity{Kind: manifest.InstanceKind, Project: "test", Name: "workload"}
	removed := manifest.Identity{Kind: manifest.StorageVolumeKind, Project: "test", Pool: "local", Name: "removed"}
	for _, scope := range []observer.Scope{observation(volume).Scope, observation(instance).Scope} {
		if err := st.Create(ctx, observer.NewCoverage(observer.CoverageSpec{Scope: scope, Connected: true, Complete: true})); err != nil {
			t.Fatal(err)
		}
	}
	for _, action := range []func() error{
		func() error { return q.guard(ctx, volume, revision) },
		func() error { return q.stageGuard(ctx, instance, revision) },
		func() error { return q.retainGuard(ctx, removed, revision) },
		func() error { return q.adoptGuard(ctx, volume, revision) },
	} {
		if err := action(); !errors.Is(err, reconcile.ErrGuard) {
			t.Fatalf("restored snapshot authorized a mutation: %v", err)
		}
	}
	controller.pools = []string{"different-pool"}
	outOfScope, err := controller.restore(ctx)
	if err != nil || outOfScope.Fresh || outOfScope.graph != nil || outOfScope.Reason != "stored_snapshot_out_of_scope" {
		t.Fatalf("stored snapshot bypassed current pool scope: %+v, %v", outOfScope, err)
	}
	if err := seedInheritedCertificateRuns(ctx, controller, nil, nil); err != nil {
		t.Fatalf("historical scope blocked startup migration: %v", err)
	}
	readback, err := reopened.Readback(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !readback.InheritedCertificates.Captured() || len(readback.InheritedCertificates.Runs) != 0 {
		t.Fatalf("unexpected migration evidence for an out-of-scope snapshot: %+v", readback.InheritedCertificates)
	}
}

func TestClusterRestoreDoesNotPublishUnscopedGraph(t *testing.T) {
	ctx := t.Context()
	members := []manifest.MemberEnrollment{{Name: "node-a", ID: uuid.New()}}
	binding := journal.Binding{Controller: uuid.New(), Server: uuid.New(), Source: uuid.New()}
	store, err := journal.InitializeCluster(ctx, filepath.Join(t.TempDir(), "journal"), binding, members)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	set, err := manifest.DecodeCluster("lab", []string{"node-a"}, strings.NewReader(`{apiVersion: "incus-ops.io/v1alpha1", kind: StorageVolume, metadata: {name: data}, spec: {pool: local, placement: {member: node-a}}}`))
	if err != nil {
		t.Fatal(err)
	}
	rev, err := store.ActivateDesiredSnapshot(ctx, journal.Revision{}, strings.Repeat("a", 40), set, nil)
	if err != nil {
		t.Fatal(err)
	}
	s := sourceController{store: store, project: "lab", pools: []string{"local"}}
	restored, err := s.restore(ctx)
	if err != nil || restored.Revision != rev || restored.Fresh || restored.graph != nil || restored.Reason != "stored_snapshot_out_of_scope" {
		t.Fatalf("unexpected cluster restore: %+v, %v", restored, err)
	}
}

func TestClusterPlacementResolvesSameNameMountsLocally(t *testing.T) {
	members := []manifest.MemberEnrollment{{Name: "node-a", ID: uuid.New()}, {Name: "node-b", ID: uuid.New()}}
	var set manifest.Set
	for _, member := range members {
		placement := &manifest.Placement{Member: member.Name}
		devices := map[string]map[string]string{"data": {"type": "disk", "pool": "local", "source": "data", "path": "/data"}}
		set.Instances = append(set.Instances, manifest.Instance{Metadata: manifest.Metadata{Project: "lab", Name: member.Name}, Spec: manifest.InstanceSpec{Placement: placement, Incus: manifest.InstanceFields{Devices: &devices}}})
		set.StorageVolumes = append(set.StorageVolumes, manifest.StorageVolume{Metadata: manifest.Metadata{Project: "lab", Name: "data"}, Spec: manifest.StorageVolumeSpec{Placement: placement, Pool: "local"}})
	}
	set.Instances[0].Spec.DependsOn = []manifest.Reference{{Kind: manifest.StorageVolumeKind, Pool: "local", Name: "data", Member: "node-b"}}
	graph, err := resolveClusterPlacement(set, members)
	if err != nil || len(graph.volumes) != 2 {
		t.Fatalf("placement: %v", err)
	}
	for _, member := range members {
		key := manifest.Identity{Kind: manifest.InstanceKind, Project: "lab", Name: member.Name}
		if graph.instances[key] != member || graph.mounts[key]["data"].Member != member.ID.String() {
			t.Fatalf("wrong mount target for %s", member.Name)
		}
	}
	first := manifest.Identity{Kind: manifest.InstanceKind, Project: "lab", Name: "node-a"}
	deps := graph.dependencies[first]
	if len(deps) != 2 || deps[0].Member != members[1].ID.String() || deps[1].Member != members[0].ID.String() {
		t.Fatalf("unexpected ordering and mount dependencies: %+v", deps)
	}
	set.Instances[0].Spec.DependsOn = nil
	set.StorageVolumes = set.StorageVolumes[:1]
	if _, err := resolveClusterPlacement(set, members); !errors.Is(err, errSnapshotScope) {
		t.Fatalf("accepted mount on another member: %v", err)
	}
}

func TestRecoveryOnlyRejectsApplyAndInitialization(t *testing.T) {
	for _, cfg := range []Config{{Apply: true, JournalPath: "unused"}, {InitializeJournal: true, JournalPath: "unused"}} {
		if err := RecoverClusterJournal(t.Context(), cfg, nil); !errors.Is(err, reconcile.ErrGuard) {
			t.Fatalf("unexpected result: %v", err)
		}
	}
}

func TestLegacyRuntimeRejectsMultiMemberSource(t *testing.T) {
	for _, members := range [][]string{{}, {"node-a", "node-b"}} {
		var cfg Config
		cfg.Git.ClusterMembers = members
		if runtime, err := New(t.Context(), cfg); runtime != nil || !errors.Is(err, errClusterDispatcherUnavailable) {
			t.Fatalf("legacy runtime accepted cluster configuration: %v", err)
		}
	}
}
