package engine

import (
	"errors"
	"strings"
	"testing"

	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"go.uber.org/zap"

	"github.com/sphr2k/incus-ops/internal/gitsource"
)

// A failed Git check names its own cause while a handoff holds the source
// (#644). The handoff state must not hide the unreachable remote.
func TestGitOutageReportsItsCauseOverHandoffState(t *testing.T) {
	ctx := t.Context()
	commit1, commit2 := strings.Repeat("1", 40), strings.Repeat("2", 40)
	baseSet, id1 := decodeManagementFixture(t, managementManifestYAML(strings.Repeat("a", 64), false))
	store, rev1 := openTestJournalWithActive(t, commit1, baseSet)
	gitErr := errors.New("fetch origin: dial tcp: lookup git.example.test: no such host")
	for _, tc := range []struct {
		name  string
		coord *fakeManagementCoordinator
	}{
		{"staged plan", &fakeManagementCoordinator{maintainPending: true, maintainStaged: commit2}},
		{"maintenance error", &fakeManagementCoordinator{maintainErr: errors.New("resume handoff worker")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sc := &sourceController{
				git:          &fakeSnapshotSource{err: gitErr},
				store:        store,
				project:      "test",
				pools:        []string{"local"},
				cacheEnabled: true,
				handoff:      &managementLifecycle{coordinator: tc.coord, store: store, dir: t.TempDir(), identity: id1},
			}
			active, err := sc.restore(ctx)
			if err != nil {
				t.Fatal(err)
			}
			got := sc.poll(ctx, &recordingModifier{st: state.WrapCore(inmem.NewState())}, zap.NewNop(), active, commit1)
			if got.Reason != "source_unverified" || got.Revision != rev1 || got.Fresh ||
				!strings.Contains(got.Detail, "no such host") || strings.Contains(got.Detail, "handoff") {
				t.Fatalf("handoff state hides the Git outage: %+v", got)
			}
			if got.graph == nil || got.usable() {
				t.Fatalf("a held handoff makes the cached source usable: %+v", got)
			}
		})
	}
}

// A refused handoff keeps management_upgrade_blocked when the Git check passes.
func TestRefusedHandoffStaysBlockedWhenGitIsFresh(t *testing.T) {
	ctx := t.Context()
	commit1, commit2 := strings.Repeat("1", 40), strings.Repeat("2", 40)
	baseSet, id1 := decodeManagementFixture(t, managementManifestYAML(strings.Repeat("a", 64), false))
	store, _ := openTestJournalWithActive(t, commit1, baseSet)
	coord := &fakeManagementCoordinator{maintainErr: errSecretCause}
	sc := &sourceController{
		git: &fakeSnapshotSource{result: gitsource.Result{
			Snapshot:        gitsource.SnapshotFromFiles(commit2, "test", [][]byte{[]byte(managementManifestYAML(strings.Repeat("b", 64), false))}),
			FetchedRevision: commit2,
			Fresh:           true,
		}},
		store:        store,
		project:      "test",
		pools:        []string{"local"},
		cacheEnabled: true,
		handoff:      &managementLifecycle{coordinator: coord, store: store, dir: t.TempDir(), identity: id1},
	}
	active, err := sc.restore(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := sc.poll(ctx, &recordingModifier{st: state.WrapCore(inmem.NewState())}, zap.NewNop(), active, commit1)
	if got.Reason != "management_upgrade_blocked" || !strings.Contains(got.Detail, "prior plan is incompatible") {
		t.Fatalf("refused handoff does not report as blocked: %+v", got)
	}
}
