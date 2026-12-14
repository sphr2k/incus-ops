package engine

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/gitsource"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
)

// The management handoff checks the -cluster-config file it renders from
// IncusOps.spec.cluster with the runtime's own parser.
func TestRenderedClusterConfigParsesInTheRuntime(t *testing.T) {
	deployment := uuid.New()
	check := ClusterConfigCheck(deployment)
	xps, oci := uuid.New(), uuid.New()
	original := &manifest.ClusterSpec{StandaloneMember: "xps", Members: []manifest.ClusterMemberSpec{{Name: "xps", Pools: []string{"local"}}}}
	data, err := original.ConfigFile(map[string]uuid.UUID{"xps": xps})
	if err != nil {
		t.Fatal(err)
	}
	if err := check(data); err != nil {
		t.Fatalf("the runtime rejects the rendered config: %v", err)
	}
	cfg, err := ParseClusterConfig(strings.NewReader(string(data)), deployment)
	if err != nil || cfg.StandaloneMember != "xps" || len(cfg.Peers()) != 0 || cfg.Members[0].Enrollment != xps {
		t.Fatalf("unexpected parse: %+v %v", cfg, err)
	}
	// A member broker carries its origin and derived epoch. Whether its
	// pins may be left to the reconciler is the runtime's decision (#500).
	both := &manifest.ClusterSpec{StandaloneMember: "xps", Members: []manifest.ClusterMemberSpec{
		{Name: "xps", Pools: []string{"local"}},
		{Name: "oci", Pools: []string{"local"}, Broker: &manifest.ClusterBrokerSpec{Address: "10.20.0.12:7443"}},
	}}
	data, err = both.ConfigFile(map[string]uuid.UUID{"xps": xps, "oci": oci})
	if err != nil {
		t.Fatal(err)
	}
	if err := check(data); err != nil && !strings.Contains(err.Error(), "pin") {
		t.Fatalf("the runtime rejects the member broker for another reason than pins: %v", err)
	}
	if err := check([]byte(`{"standaloneMember":"xps","members":[]}`)); err == nil {
		t.Fatal("an empty enrollment passed the check")
	}
}

// clusterManagementManifestYAML declares the management fixture as a
// one-member cluster on xps.
func clusterManagementManifestYAML(digest string) string {
	doc := managementManifestYAML(digest, false)
	doc = strings.ReplaceAll(doc, "  storagePool: local\n", "  storagePool: local\n  placement: {member: xps}\n")
	doc = strings.Replace(doc, "spec:\n  pool: local\n", "spec:\n  pool: local\n  placement: {member: xps}\n", 1)
	return strings.Replace(doc, "  brokerProviders: [broker-files]\n",
		"  brokerProviders: [broker-files]\n  cluster:\n    standaloneMember: xps\n    members: [{name: xps, pools: [local]}]\n", 1)
}

// A standalone runtime stages the switch for a revision that adds the
// declaration, after planning its journal's migration; it never activates
// the revision itself. A cluster runtime requires its own members.
func TestStandaloneSourceStagesTheClusterSwitch(t *testing.T) {
	ctx := t.Context()
	commit1, commit2 := strings.Repeat("1", 40), strings.Repeat("2", 40)
	digest := strings.Repeat("a", 64)
	base, id1 := decodeManagementFixture(t, managementManifestYAML(digest, false))
	clusterDoc := clusterManagementManifestYAML(digest)
	desired, id2 := decodeManagementFixture(t, clusterDoc)
	if id1 == id2 || desired.Cluster() == nil {
		t.Fatal("the declaration does not change the management identity")
	}
	store, rev1 := openTestJournalWithActive(t, commit1, base)
	coordinator := &fakeManagementCoordinator{}
	var staged manifest.Set
	coordinator.onSchedule = func(_, _ string, _, next manifest.Set) error { staged = next; return nil }
	dir := t.TempDir()
	sc := &sourceController{
		git: &fakeSnapshotSource{result: gitsource.Result{
			Snapshot:        gitsource.SnapshotFromFiles(commit2, "test", [][]byte{[]byte(clusterDoc)}),
			FetchedRevision: commit2, Fresh: true,
		}},
		store: store, project: "test", pools: []string{"local"}, managementIdentity: id1,
		handoff: &managementLifecycle{coordinator: coordinator, store: store, dir: dir, identity: id1},
	}
	active, err := sc.restore(ctx)
	if err != nil {
		t.Fatal(err)
	}
	active.Fresh = true
	mod := &recordingModifier{st: state.WrapCore(inmem.NewState())}
	next := sc.poll(ctx, mod, nil, active, commit1)
	if next.Reason != "management_upgrade_pending" || next.Revision != rev1 || coordinator.scheduleCalls != 1 || staged.Cluster() == nil {
		t.Fatalf("the switch was not staged: %+v (%d calls)", next, coordinator.scheduleCalls)
	}

	// The migration plan runs against the open journal and writes nothing.
	migration := journal.ClusterMigration{Members: desired.Cluster().CompileEnrollments(), Original: "xps", Pools: []string{"other"}}
	if _, err := store.CheckClusterMigration(ctx, migration, desired); err == nil {
		t.Fatal("a journal with volumes outside the approved pools passed the migration plan")
	}
	migration.Pools = []string{"local"}
	if report, err := store.CheckClusterMigration(ctx, migration, desired); err != nil || report.AlreadyCluster {
		t.Fatalf("the migration plan failed: %+v %v", report, err)
	}
	if revision, _, err := store.ActiveSnapshot(ctx); err != nil || revision != rev1 {
		t.Fatal("the migration plan changed the journal")
	}

	// A runtime without a management handoff never activates the revision.
	sc.handoff, sc.managementIdentity = nil, ""
	if next := sc.poll(ctx, mod, nil, active, commit1); next.Fresh || next.Revision != rev1 {
		t.Fatalf("a standalone runtime activated a cluster revision: %+v", next)
	}

	enrolled := []manifest.MemberEnrollment{{Name: "xps", ID: uuid.New()}, {Name: "oci", ID: uuid.New()}}
	cluster := &sourceController{project: "test", pools: []string{"local"}, members: enrolled[:1]}
	if _, err := cluster.compileGraph(desired); err != nil {
		t.Fatalf("the cluster runtime rejects its own declaration: %v", err)
	}
	// A declaration that drops an enrolled member is a removal, which
	// compiles under the members it keeps.
	cluster.members = enrolled
	if _, err := cluster.compileGraph(desired); err != nil {
		t.Fatalf("a removal of a member does not compile under the members it keeps: %v", err)
	}
	// A declared member that is not enrolled is no removal.
	cluster.members = enrolled[1:]
	if _, err := cluster.compileGraph(desired); err == nil {
		t.Fatal("a declaration of a member that is not enrolled compiled")
	}
	cluster.members = enrolled[:1]
	desired.IncusOps.Spec.Cluster.Members[0].Enrollment = uuid.NewString()
	if _, err := cluster.compileGraph(desired); err == nil {
		t.Fatal("a declaration of another enrollment compiled")
	}
}

// twoMemberSwitchYAML enrolls xps and oci on an OVN role network and places
// the existing volume data on volumeMember.
func twoMemberSwitchYAML(digest, volumeMember string) string {
	doc := managementManifestYAML(digest, false)
	doc = strings.Replace(doc, "spec:\n  type: bridge\n  config:\n    ipv4.address: 10.200.0.1/24\n    ipv4.nat: \"false\"\n    ipv6.address: none\n",
		"spec:\n  type: ovn\n  existing: true\n", 1)
	doc = strings.ReplaceAll(doc, "  storagePool: local\n", "  storagePool: local\n  placement: {member: xps}\n")
	doc = strings.Replace(doc, "spec:\n  pool: local\n", "spec:\n  pool: local\n  placement: {member: "+volumeMember+"}\n", 1)
	return strings.Replace(doc, "  brokerProviders: [broker-files]\n", `  brokerProviders: [broker-files]
  cluster:
    standaloneMember: xps
    members:
      - {name: xps, pools: [local]}
      - {name: oci, pools: [local], broker: {address: "10.200.0.12:7443"}}
`, 1)
}

// A switch revision that moves an existing resource off the standalone
// member is refused before the handoff is scheduled: the successor would
// migrate the journal with everything on the standalone member and then
// fail to activate the revision on every start.
func TestClusterSwitchRefusesToMoveExistingResources(t *testing.T) {
	ctx := t.Context()
	commit1, commit2 := strings.Repeat("1", 40), strings.Repeat("2", 40)
	digest := strings.Repeat("a", 64)
	base, id1 := decodeManagementFixture(t, managementManifestYAML(digest, false))
	store, rev1 := openTestJournalWithActive(t, commit1, base)
	stays, _ := decodeManagementFixture(t, twoMemberSwitchYAML(digest, "xps"))
	moves, _ := decodeManagementFixture(t, twoMemberSwitchYAML(digest, "oci"))
	migration := journal.ClusterMigration{Members: moves.Cluster().CompileEnrollments(), Original: "xps", Pools: []string{"local"}}
	if _, err := store.CheckClusterMigration(ctx, migration, stays); err != nil {
		t.Fatalf("a switch that keeps every resource in place is refused: %v", err)
	}
	if _, err := store.CheckClusterMigration(ctx, migration, moves); !errors.Is(err, journal.ErrPlacementTransition) {
		t.Fatalf("a switch that moves a volume passed: %v", err)
	}

	coordinator := &fakeManagementCoordinator{}
	sc := &sourceController{
		git: &fakeSnapshotSource{result: gitsource.Result{
			Snapshot:        gitsource.SnapshotFromFiles(commit2, "test", [][]byte{[]byte(twoMemberSwitchYAML(digest, "oci"))}),
			FetchedRevision: commit2, Fresh: true,
		}},
		store: store, project: "test", pools: []string{"local"}, managementIdentity: id1,
		handoff: &managementLifecycle{coordinator: coordinator, store: store, dir: t.TempDir(), identity: id1},
	}
	active, err := sc.restore(ctx)
	if err != nil {
		t.Fatal(err)
	}
	active.Fresh = true
	next := sc.poll(ctx, &recordingModifier{st: state.WrapCore(inmem.NewState())}, nil, active, commit1)
	if next.Reason != "management_upgrade_blocked" || next.Revision != rev1 || coordinator.scheduleCalls != 0 {
		t.Fatalf("the moving switch was scheduled: %+v (%d calls)", next, coordinator.scheduleCalls)
	}
}

// After the switch, the deployment runs in cluster mode: the journal is
// migrated and the runtime holds the member enrollment. A revision that
// changes only the release image is a management handoff like any other;
// the cluster block it carries unchanged must not block it.
func TestClusterModeReleaseUpgradeSchedules(t *testing.T) {
	ctx := t.Context()
	commit1, commit2, commit3 := strings.Repeat("1", 40), strings.Repeat("2", 40), strings.Repeat("3", 40)
	digest, next := strings.Repeat("a", 64), strings.Repeat("b", 64)
	base, _ := decodeManagementFixture(t, managementManifestYAML(digest, false))
	switched, id2 := decodeManagementFixture(t, twoMemberSwitchYAML(digest, "xps"))
	upgradeDoc := twoMemberSwitchYAML(next, "xps")
	upgraded, id3 := decodeManagementFixture(t, upgradeDoc)
	if id2 == id3 {
		t.Fatal("the release does not change the management identity")
	}
	if transition, err := upgraded.ManagementTransition(switched); err != nil || transition.Cluster || !transition.ImageChanged {
		t.Fatalf("a release-only revision is not a release handoff: %+v %v", transition, err)
	}

	// The successor migrated the standalone journal and activated the
	// switch revision.
	file := filepath.Join(t.TempDir(), "journal")
	binding := journal.Binding{Controller: uuid.New(), Server: uuid.New(), Source: uuid.New()}
	standalone, err := journal.Initialize(ctx, file, binding)
	if err != nil {
		t.Fatal(err)
	}
	rev1, err := standalone.ActivateDesiredSnapshot(ctx, journal.Revision{}, commit1, base, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = standalone.Close()
	enrolled := []manifest.MemberEnrollment{{Name: "oci", ID: uuid.New()}, {Name: "xps", ID: uuid.New()}}
	store, migrated, err := journal.OpenOrMigrateCluster(ctx, file, binding,
		journal.ClusterMigration{Members: enrolled, Original: "xps", Pools: []string{"local"}})
	if err != nil || !migrated {
		t.Fatalf("migration: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if _, err := store.ActivateDesiredSnapshot(ctx, rev1, commit2, switched, nil); err != nil {
		t.Fatal(err)
	}

	coordinator := &fakeManagementCoordinator{}
	var previous, desired manifest.Set
	coordinator.onSchedule = func(_, _ string, before, after manifest.Set) error { previous, desired = before, after; return nil }
	sc := &sourceController{
		git: &fakeSnapshotSource{result: gitsource.Result{
			Snapshot:        gitsource.SnapshotFromFiles(commit3, "test", [][]byte{[]byte(upgradeDoc)}),
			FetchedRevision: commit3, Fresh: true,
		}},
		store: store, project: "test", pools: []string{"local"}, members: enrolled, managementIdentity: id2,
		handoff: &managementLifecycle{coordinator: coordinator, store: store, dir: t.TempDir(), identity: id2},
	}
	active, err := sc.restore(ctx)
	if err != nil || active.graph == nil {
		t.Fatalf("restore: %+v %v", active, err)
	}
	active.Fresh = true
	result := sc.poll(ctx, &recordingModifier{st: state.WrapCore(inmem.NewState())}, nil, active, active.Revision.Commit)
	if result.Reason != "management_upgrade_pending" || coordinator.scheduleCalls != 1 {
		t.Fatalf("the release upgrade of a cluster deployment was not scheduled: %+v (%d calls)", result, coordinator.scheduleCalls)
	}
	if previous.Cluster() == nil || desired.Cluster() == nil {
		t.Fatal("the scheduled handoff lost the cluster declaration")
	}
}
