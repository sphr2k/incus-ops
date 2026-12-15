package engine

import (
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

// twoMemberOciLine is the declaration of the member that a removal drops.
const twoMemberOciLine = "      - {name: oci, pools: [local], broker: {address: \"10.200.0.12:7443\"}}\n"

// openClusterJournal opens a cluster journal enrolling members and activates
// set under commit.
func openClusterJournal(t *testing.T, commit string, set manifest.Set, members []manifest.MemberEnrollment) (*journal.Journal, journal.Revision) {
	t.Helper()
	ctx := t.Context()
	file := filepath.Join(t.TempDir(), "journal")
	binding := journal.Binding{Controller: uuid.New(), Server: uuid.New(), Source: uuid.New()}
	store, err := journal.InitializeCluster(ctx, file, binding, members)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	rev, err := store.ActivateDesiredSnapshot(ctx, journal.Revision{}, commit, set, nil)
	if err != nil {
		t.Fatal(err)
	}
	return store, rev
}

// removalSource is a cluster runtime of members whose Git source offers
// candidate under commit2, with the management handoff of identity.
func removalSource(t *testing.T, store *journal.Journal, identity, commit2, candidate string, members []manifest.MemberEnrollment, coordinator *fakeManagementCoordinator) *sourceController {
	t.Helper()
	return &sourceController{
		git: &fakeSnapshotSource{result: gitsource.Result{
			Snapshot:        gitsource.SnapshotFromFiles(commit2, "test", [][]byte{[]byte(candidate)}),
			FetchedRevision: commit2, Fresh: true,
		}},
		store: store, project: "test", pools: []string{"local"}, managementIdentity: identity, members: members,
		handoff: &managementLifecycle{coordinator: coordinator, store: store, dir: t.TempDir(), identity: identity},
	}
}

func pollRemoval(t *testing.T, sc *sourceController, commit1 string) sourceSpec {
	t.Helper()
	ctx := t.Context()
	active, err := sc.restore(ctx)
	if err != nil {
		t.Fatal(err)
	}
	active.Fresh = true
	return sc.poll(ctx, &recordingModifier{st: state.WrapCore(inmem.NewState())}, nil, active, commit1)
}

// A candidate that only drops an empty member is a management handoff. The
// running cluster runtime never activates it itself.
func TestMemberRemovalIsAHandoffNotALiveActivation(t *testing.T) {
	commit1, commit2 := strings.Repeat("1", 40), strings.Repeat("2", 40)
	digest := strings.Repeat("a", 64)
	members := []manifest.MemberEnrollment{{Name: "xps", ID: uuid.New()}, {Name: "oci", ID: uuid.New()}}
	base, identity := decodeManagementFixture(t, twoMemberSwitchYAML(digest, "xps"))
	store, rev1 := openClusterJournal(t, commit1, base, members)
	removal := strings.Replace(twoMemberSwitchYAML(digest, "xps"), twoMemberOciLine, "", 1)
	coordinator := &fakeManagementCoordinator{}
	next := pollRemoval(t, removalSource(t, store, identity, commit2, removal, members, coordinator), commit1)
	if coordinator.scheduleCalls != 1 || next.Reason != "management_upgrade_pending" {
		t.Fatalf("the removal was not scheduled as a handoff: %+v (%d calls)", next, coordinator.scheduleCalls)
	}
	if revision, err := store.Active(t.Context()); err != nil || revision != rev1 {
		t.Fatalf("the removal was activated live: %+v, %v", revision, err)
	}
}

// A removal while the member still holds a volume is blocked before the
// handoff is scheduled, and the cause is reported as the handoff detail.
func TestMemberRemovalIsBlockedWhileTheMemberHoldsRecords(t *testing.T) {
	commit1, commit2 := strings.Repeat("1", 40), strings.Repeat("2", 40)
	digest := strings.Repeat("a", 64)
	members := []manifest.MemberEnrollment{{Name: "xps", ID: uuid.New()}, {Name: "oci", ID: uuid.New()}}
	base, identity := decodeManagementFixture(t, twoMemberSwitchYAML(digest, "oci"))
	store, rev1 := openClusterJournal(t, commit1, base, members)
	removal := strings.Replace(twoMemberSwitchYAML(digest, "xps"), twoMemberOciLine, "", 1)
	coordinator := &fakeManagementCoordinator{}
	next := pollRemoval(t, removalSource(t, store, identity, commit2, removal, members, coordinator), commit1)
	if next.Reason != "management_upgrade_blocked" || !strings.Contains(next.Detail, "cluster member oci still holds records") ||
		!strings.Contains(next.Detail, "volumes [data]") || coordinator.scheduleCalls != 0 {
		t.Fatalf("the removal of a member that holds a volume was scheduled: %+v (%d calls)", next, coordinator.scheduleCalls)
	}
	if revision, err := store.Active(t.Context()); err != nil || revision != rev1 {
		t.Fatalf("a blocked removal changed the revision: %+v, %v", revision, err)
	}
}
