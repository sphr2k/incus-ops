package journal

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/ownership"
)

var testBinding = Binding{
	Controller: uuid.MustParse("11111111-1111-4111-8111-111111111111"),
	Server:     uuid.MustParse("22222222-2222-4222-8222-222222222222"),
	Source:     uuid.MustParse("33333333-3333-4333-8333-333333333333"),
}

var testKey = manifest.Identity{Kind: manifest.InstanceKind, Project: "sandbox", Name: "demo-app"}
var revisionOne = strings.Repeat("a", 40)
var revisionTwo = strings.Repeat("b", 40)

func newJournal(t *testing.T) (*Journal, string, Revision) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "journal.db")
	j, err := Initialize(t.Context(), path, testBinding)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := j.Close(); err != nil {
			t.Error(err)
		}
	})
	revision, err := j.Activate(t.Context(), Revision{}, revisionOne)
	if err != nil {
		t.Fatal(err)
	}
	return j, path, revision
}

func request(rev Revision, action Action) Request {
	return Request{
		Key: testKey, Revision: rev, Action: action, Lifecycle: Persistent,
		DesiredHash: Hash([]byte("desired fixture")), Postcondition: Hash([]byte("native fixture")),
		OwnedFields: []ownership.Field{{Kind: ownership.Config, Name: "limits.cpu"}},
	}
}

func readEntry(t *testing.T, j *Journal) Entry {
	t.Helper()
	entry, err := j.Get(t.Context(), testKey)
	if err != nil {
		t.Fatal(err)
	}
	return entry
}

func nextMarker(t *testing.T, j *Journal, req Request) Marker {
	t.Helper()
	marker, err := j.NextMarker(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	return marker
}

func recordFixture(t *testing.T, j *Journal, req Request, nativeUUID string) Marker {
	t.Helper()
	marker := nextMarker(t, j, req)
	member := req.Member
	if req.Key.Kind == manifest.StorageVolumeKind {
		member = req.Key.Member
	}
	observed := Live{Present: true, Marker: marker, Fingerprint: req.Postcondition, NativeUUID: nativeUUID, Member: member}
	if err := j.RecordObserved(t.Context(), req, marker, observed); err != nil {
		t.Fatal(err)
	}
	return marker
}

func TestRecordObservedAfterRestart(t *testing.T) {
	ctx := t.Context()
	j, path, rev := newJournal(t)
	create := request(rev, Create)
	create.BaseImage = Hash([]byte("image"))
	marker := nextMarker(t, j, create)
	if entries, err := j.List(ctx); err != nil || len(entries) != 0 {
		t.Fatalf("marker admission wrote state: %+v, %v", entries, err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	j, err := Open(ctx, path, testBinding)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = j.Close() }()
	live := Live{Present: true, Marker: marker, NativeUUID: uuid.NewString(), Fingerprint: create.Postcondition}
	foreign := live
	foreign.Marker.Controller = uuid.New()
	if err := j.RecordObserved(ctx, create, foreign.Marker, foreign); !errors.Is(err, ErrOwnership) {
		t.Fatalf("foreign readback: %v", err)
	}
	foreign = live
	foreign.Fingerprint = Hash([]byte("unexpected projection"))
	if err := j.RecordObserved(ctx, create, marker, foreign); !errors.Is(err, ErrOwnership) {
		t.Fatalf("different projection: %v", err)
	}
	if err := j.RecordObserved(ctx, create, marker, live); err != nil {
		t.Fatal(err)
	}
	next, err := j.Activate(ctx, rev, revisionTwo)
	if err != nil {
		t.Fatal(err)
	}
	update := request(rev, Update)
	update.Live = live
	update.DesiredHash = Hash([]byte("next desired state"))
	if _, err := j.NextMarker(ctx, update); !errors.Is(err, ErrStale) {
		t.Fatalf("stale revision admitted: %v", err)
	}
	update.Revision = next
	updated := nextMarker(t, j, update)
	if updated.Resource != marker.Resource || updated.Desired != update.DesiredHash {
		t.Fatalf("incorrect update marker: %+v", updated)
	}
	observed := Live{Present: true, Marker: updated, NativeUUID: uuid.NewString(), Fingerprint: update.Postcondition}
	if err := j.RecordObserved(ctx, update, updated, observed); !errors.Is(err, ErrOwnership) {
		t.Fatalf("different incarnation: %v", err)
	}
	observed.NativeUUID = live.NativeUUID
	if err := j.RecordObserved(ctx, update, updated, observed); err != nil {
		t.Fatal(err)
	}
	applied := readEntry(t, j).Applied
	if applied == nil || applied.Marker != updated || applied.NativeUUID != live.NativeUUID || applied.BaseImage != create.BaseImage || applied.Revision != next {
		t.Fatalf("unexpected applied ownership: %+v", applied)
	}
}

func TestRecordObservedRebuildRequiresExactConfirmation(t *testing.T) {
	j, _, rev := newJournal(t)
	req := request(rev, Create)
	req.Lifecycle = Disposable
	native := uuid.NewString()
	marker := recordFixture(t, j, req, native)
	req.Action = Rebuild
	req.Live = Live{Present: true, Marker: marker, NativeUUID: native, Fingerprint: Hash([]byte("live precondition"))}
	req.RootSource = Hash([]byte("next root source"))
	req.BaseImage = Hash([]byte("next root fingerprint"))
	req.RebuildSubject = Hash([]byte("disposable root"))
	req.ConfirmRebuild = RebuildConfirmation(req)
	req.Postcondition = Hash([]byte("updated projection"))
	if _, err := j.NextMarker(t.Context(), req); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("obsolete confirmation admitted: %v", err)
	}
	req.ConfirmRebuild = RebuildConfirmation(req)
	rebuilt := recordFixture(t, j, req, native)
	if applied := readEntry(t, j).Applied; rebuilt.Resource != marker.Resource || applied.BaseImage != req.BaseImage || applied.RootSource != req.RootSource {
		t.Fatalf("unexpected rebuilt ownership: %+v", applied)
	}
}

func TestForgetAbsentFencesOwnershipAndBinding(t *testing.T) {
	j, _, rev := newJournal(t)
	ctx := t.Context()
	marker := recordFixture(t, j, request(rev, Create), "")
	wrong := marker
	wrong.Resource = uuid.New()
	if err := j.ForgetAbsent(ctx, testKey, rev, wrong); !errors.Is(err, ErrOwnership) {
		t.Fatalf("different incarnation: %v", err)
	}
	rev, err := j.Activate(ctx, rev, revisionTwo)
	if err != nil {
		t.Fatal(err)
	}
	if err := j.ForgetAbsent(ctx, testKey, rev, marker); err != nil {
		t.Fatal(err)
	}
	fresh := recordFixture(t, j, request(rev, Create), "")
	if fresh.Resource == marker.Resource {
		t.Fatal("new create reused forgotten ownership")
	}
	rev, err = j.ActivateSnapshotWithBindings(ctx, rev, rev.Commit, 1, []manifest.Identity{testKey})
	if err != nil {
		t.Fatal(err)
	}
	if err := j.ForgetAbsent(ctx, testKey, rev, fresh); !errors.Is(err, ErrOwnership) {
		t.Fatalf("bound identity: %v", err)
	}

}

func TestJournalStopsOnBackingStoreFailure(t *testing.T) {
	j, _, rev := newJournal(t)
	req := request(rev, Create)
	marker := nextMarker(t, j, req)
	if err := j.store.Close(); err != nil {
		t.Fatal(err)
	}
	live := Live{Present: true, Marker: marker, Fingerprint: req.Postcondition}
	if err := j.RecordObserved(t.Context(), req, marker, live); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("failed persistence returned %v", err)
	}
	if _, err := j.Get(t.Context(), testKey); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("faulted journal returned %v", err)
	}
}

func TestJournalRejectsLossAndWrongBinding(t *testing.T) {
	j, path, _ := newJournal(t)
	if _, err := Open(t.Context(), path, testBinding); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("second writer lock = %v", err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	wrong := testBinding
	wrong.Server = uuid.New()
	if _, err := Open(t.Context(), path, wrong); !errors.Is(err, ErrWrongJournal) {
		t.Fatalf("wrong journal returned %v", err)
	}
	if _, err := Initialize(t.Context(), path, testBinding); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("reinitialization returned %v", err)
	}
	missing := filepath.Join(t.TempDir(), "missing.db")
	if _, err := Open(t.Context(), missing, testBinding); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("missing journal returned %v", err)
	}
	if _, err := os.Stat(missing); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("open recreated missing journal: %v", err)
	}
}

// A smaller candidate is admitted: ADR-043 has no percentage threshold for
// mass changes. The stored size still fences a changed count for the same commit.
func TestSnapshotShrinkIsAdmittedAfterRestart(t *testing.T) {
	ctx := t.Context()
	j, file, first := newJournal(t)
	accepted := strings.Repeat("c", 40)
	next, err := j.ActivateSnapshot(ctx, first, accepted, 7)
	if err != nil {
		t.Fatal(err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(ctx, file, testBinding)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	shrunk, err := reopened.ActivateSnapshot(ctx, next, strings.Repeat("d", 40), 3)
	if err != nil {
		t.Fatalf("shrinking snapshot was refused: %v", err)
	}
	if _, err := reopened.ActivateSnapshot(ctx, shrunk, strings.Repeat("d", 40), 6); !errors.Is(err, ErrWrongJournal) {
		t.Fatalf("changed size for the same commit was accepted: %v", err)
	}
	active, err := reopened.Active(ctx)
	if err != nil || active != shrunk {
		t.Fatalf("journal did not keep the admitted revision: %+v, %v", active, err)
	}
}
