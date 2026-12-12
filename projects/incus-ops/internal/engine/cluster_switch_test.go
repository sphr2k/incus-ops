package engine

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/gitsource"
)

const switchXPS = "aaaaaaaa-0000-4000-8000-000000000001"

// clusterManagementManifestYAML declares the management fixture in cluster
// mode: everything on xps, and oci enrolled with its broker.
func clusterManagementManifestYAML(digest string) string {
	doc := strings.ReplaceAll(managementManifestYAML(digest, false), "\nspec:\n  source:", "\nspec:\n  placement: {member: xps}\n  source:")
	doc = strings.Replace(doc, "  name: data\n  project: test\nspec:\n", "  name: data\n  project: test\nspec:\n  placement: {member: xps}\n", 1)
	return strings.Replace(doc, "    gitToken: {provider: local-files, key: git-token}\n", `    gitToken: {provider: local-files, key: git-token}
  cluster:
    standaloneMember: xps
    members:
      - name: xps
        enrollment: `+switchXPS+`
        pools: [local]
      - name: oci
        enrollment: bbbbbbbb-0000-4000-8000-000000000002
        pools: [local, fast]
        broker:
          address: 198.51.100.20:7443
          epoch: eeeeeeee-0000-4000-8000-00000000000b
          pins: [`+strings.Repeat("2b", 32)+`]
`, 1)
}

// The file the management handoff stages from IncusOps.spec.cluster is the
// -cluster-config file this runtime reads.
func TestManifestClusterDeclarationRendersTheClusterConfigFile(t *testing.T) {
	set, _ := decodeManagementFixture(t, clusterManagementManifestYAML(strings.Repeat("a", 64)))
	declared := set.Cluster()
	data, err := declared.ConfigFile()
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := ParseClusterConfig(bytes.NewReader(data), clusterDeployment)
	if err != nil {
		t.Fatalf("staged cluster config rejected: %v\n%s", err, data)
	}
	original, other := cfg.member("xps"), cfg.member("oci")
	if cfg.StandaloneMember != "xps" || original == nil || original.hasTCPBroker() || other == nil ||
		other.Broker.Origin != "https://198.51.100.20:7443" || other.Broker.Deployment != clusterDeployment ||
		len(other.Broker.Pins) != 1 || len(other.Pools) != 2 {
		t.Fatalf("unexpected enrollment: %+v", cfg)
	}
	if !declared.SameEnrollments(cfg.Enrollments()) {
		t.Fatal("parsed enrollment differs from the declaration")
	}
}

func TestStandaloneSourceAdmitsAClusterDeclarationOnlyAsAHandoff(t *testing.T) {
	ctx := t.Context()
	commit1, commit2 := strings.Repeat("1", 40), strings.Repeat("2", 40)
	digest := strings.Repeat("a", 64)
	baseSet, id1 := decodeManagementFixture(t, managementManifestYAML(digest, false))
	store, rev1 := openTestJournalWithActive(t, commit1, baseSet)
	candidate := clusterManagementManifestYAML(digest)
	git := &fakeSnapshotSource{result: gitsource.Result{
		Snapshot:        gitsource.SnapshotFromFiles(commit2, "test", [][]byte{[]byte(candidate)}),
		FetchedRevision: commit2, Fresh: true,
	}}
	mod := &recordingModifier{st: state.WrapCore(inmem.NewState())}

	// With the management handoff, the declaration becomes its candidate.
	coord := &fakeManagementCoordinator{}
	lifecycle := &managementLifecycle{coordinator: coord, store: store, dir: t.TempDir(), identity: id1}
	sc := &sourceController{git: git, store: store, project: "test", pools: []string{"local"}, managementIdentity: id1, handoff: lifecycle}
	active, err := sc.restore(ctx)
	if err != nil {
		t.Fatal(err)
	}
	active.Fresh = true
	next := sc.poll(ctx, mod, nil, active, commit1)
	if coord.scheduleCalls != 1 || next.Revision != rev1 || next.Fresh || next.Reason != "management_upgrade_pending" {
		t.Fatalf("cluster switch not scheduled as a handoff: %d calls, %+v", coord.scheduleCalls, next)
	}

	// Without one, a standalone runtime never activates a cluster snapshot.
	plain := &sourceController{git: git, store: store, project: "test", pools: []string{"local"}}
	if active, err = plain.restore(ctx); err != nil {
		t.Fatal(err)
	}
	active.Fresh = true
	next = plain.poll(ctx, mod, nil, active, commit1)
	if next.Revision != rev1 || next.Fresh || next.Reason != "cluster_switch_requires_management_handoff" {
		t.Fatalf("standalone runtime activated a cluster snapshot: %+v", next)
	}
}

func TestSourceCompilesAClusterDeclarationOnlyUnderItsEnrollment(t *testing.T) {
	set, _ := decodeManagementFixture(t, clusterManagementManifestYAML(strings.Repeat("a", 64)))
	declared := set.Cluster()
	standalone := sourceController{project: "test", pools: []string{"local"}}
	g, err := standalone.compileGraph(set)
	if err != nil {
		t.Fatalf("switch candidate rejected: %v", err)
	}
	if len(g.members) != 2 {
		t.Fatalf("graph not keyed by the declared members: %+v", g.members)
	}
	matching := standalone
	matching.members = declared.Enrollments()
	if _, err := matching.compileGraph(set); err != nil {
		t.Fatalf("declaration matching the runtime enrollment rejected: %v", err)
	}
	reenrolled := standalone
	reenrolled.members = declared.Enrollments()
	reenrolled.members[1].ID = uuid.New()
	if _, err := reenrolled.compileGraph(set); !errors.Is(err, errSnapshotScope) {
		t.Fatalf("declaration differing from the runtime enrollment accepted: %v", err)
	}
}
