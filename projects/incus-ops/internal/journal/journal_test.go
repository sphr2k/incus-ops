package journal

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
var operationID = uuid.MustParse("44444444-4444-4444-8444-444444444444")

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

func prepare(t *testing.T, j *Journal, req Request) Intent {
	t.Helper()
	intent, err := j.Prepare(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	return intent
}

func noCall(t *testing.T) func(context.Context, Intent) (uuid.UUID, error) {
	t.Helper()
	return func(context.Context, Intent) (uuid.UUID, error) {
		t.Error("unsafe transition reached the native callback")
		return uuid.Nil, nil
	}
}

func TestJournalFencesRevisionsAndOwnership(t *testing.T) {
	j, path, rev := newJournal(t)
	planned := prepare(t, j, request(rev, Create))
	next, err := j.Activate(t.Context(), rev, revisionTwo)
	if err != nil || next.Generation != rev.Generation+1 {
		t.Fatalf("activate = %+v, %v", next, err)
	}
	if err := j.Submit(t.Context(), testKey, planned.ID, noCall(t)); !errors.Is(err, ErrStale) {
		t.Fatalf("stale Submit returned %v", err)
	}
	if _, err := j.Activate(t.Context(), rev, revisionOne); !errors.Is(err, ErrStale) {
		t.Fatalf("stale activation returned %v", err)
	}
	if _, err := j.Activate(t.Context(), next, revisionOne); !errors.Is(err, ErrRegression) {
		t.Fatalf("regressing activation returned %v", err)
	}
	if err := j.AbandonPrepared(t.Context(), testKey, planned.ID); err != nil {
		t.Fatal(err)
	}

	foreign := request(next, Create)
	foreign.Live = Live{Present: true, Fingerprint: Hash([]byte("incus revision 4"))}
	if _, err := j.Prepare(t.Context(), foreign); !errors.Is(err, ErrOwnership) {
		t.Fatalf("foreign create collision returned %v", err)
	}
	foreign.Action = Adopt
	foreign.AdoptionSubject = Hash([]byte("native resource identity"))
	foreign.ConfirmAdopt = Hash([]byte("incus revision 3"))
	if _, err := j.Prepare(t.Context(), foreign); !errors.Is(err, ErrOwnership) {
		t.Fatalf("adoption with stale live fingerprint returned %v", err)
	}
	foreign.ConfirmAdopt = j.AdoptionConfirmation(foreign)
	intent := prepare(t, j, foreign)
	if intent.Marker.Resource == planned.Marker.Resource {
		t.Fatal("abandoned resource identity was reissued")
	}
	if err := j.Submit(t.Context(), testKey, intent.ID, func(_ context.Context, pending Intent) (uuid.UUID, error) {
		if pending.Phase != Submitting || readEntry(t, j).Pending.Phase != Submitting {
			t.Fatal("submission callback ran before the journal boundary")
		}
		return operationID, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := j.Verify(t.Context(), testKey, intent.ID, intent.Marker, intent.Postcondition); err != nil {
		t.Fatal(err)
	}
	if err := j.Commit(t.Context(), testKey, intent.ID); err != nil {
		t.Fatal(err)
	}

	update := request(next, Update)
	update.Live = foreign.Live
	if _, err := j.Prepare(t.Context(), update); !errors.Is(err, ErrOwnership) {
		t.Fatalf("unmarked replacement returned %v", err)
	}
	update.Live.Marker = intent.Marker
	update.Action = Rebuild
	if _, err := j.Prepare(t.Context(), update); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("persistent rebuild returned %v", err)
	}
	update.Action = "delete"
	if _, err := j.Prepare(t.Context(), update); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("deletion returned %v", err)
	}
	if err := j.Retain(t.Context(), testKey, next, intent.Marker); err != nil {
		t.Fatal(err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(t.Context(), path, testBinding)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	entry := readEntry(t, reopened)
	if entry.Pending != nil || entry.Applied == nil || !entry.Applied.Retained || entry.Applied.Marker != intent.Marker {
		t.Fatalf("retention lost committed ownership: %+v", entry)
	}
	if _, err := reopened.Activate(t.Context(), next, revisionOne); !errors.Is(err, ErrRegression) {
		t.Fatalf("reopened journal accepted retired revision: %v", err)
	}
}

func TestJournalStopsOnBackingStoreFailure(t *testing.T) {
	j, _, rev := newJournal(t)
	intent := prepare(t, j, request(rev, Create))
	if err := j.store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := j.Submit(t.Context(), testKey, intent.ID, noCall(t)); !errors.Is(err, ErrUnavailable) {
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
	wrong.Server = operationID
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

func TestJournalCrashAndRecovery(t *testing.T) {
	for _, phase := range []Phase{Prepared, Submitting, Submitted, Verified} {
		t.Run(string(phase), func(t *testing.T) {
			j, path, _ := newJournal(t)
			if err := j.Close(); err != nil {
				t.Fatal(err)
			}
			child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestJournalProcess$")
			child.Env = append(os.Environ(), "INCUS_JOURNAL_CRASH_DB="+path, "INCUS_JOURNAL_CRASH_PHASE="+string(phase))
			output, err := child.CombinedOutput()
			var exited *exec.ExitError
			if !errors.As(err, &exited) || exited.ExitCode() != 94 {
				t.Fatalf("child did not exit at %s: %v\n%s", phase, err, output)
			}

			reopened, err := Open(t.Context(), path, testBinding)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = reopened.Close() }()
			intent := readEntry(t, reopened).Pending
			if intent == nil || intent.Phase != phase {
				t.Fatalf("after crash in %s, recovered %+v", phase, intent)
			}
			if phase == Prepared {
				if err := reopened.AbandonPrepared(t.Context(), testKey, intent.ID); err != nil {
					t.Fatal(err)
				}
				if readEntry(t, reopened).Pending != nil {
					t.Fatal("prepared intent was not abandoned")
				}
				return
			}
			if err := reopened.Submit(t.Context(), testKey, intent.ID, noCall(t)); !errors.Is(err, ErrTransition) {
				t.Fatalf("unsafe retry returned %v", err)
			}
			raw, err := os.ReadFile(path + ".native")
			if err != nil {
				t.Fatal(err)
			}
			var live fakeNative
			if err := json.Unmarshal(raw, &live); err != nil {
				t.Fatal(err)
			}
			if err := reopened.Verify(t.Context(), testKey, intent.ID, live.Marker, Hash([]byte("wrong"))); !errors.Is(err, ErrUncertain) {
				t.Fatalf("wrong postcondition returned %v", err)
			}
			if err := reopened.Verify(t.Context(), testKey, intent.ID, live.Marker, live.Hash); err != nil {
				t.Fatal(err)
			}
			if err := reopened.Commit(t.Context(), testKey, intent.ID); err != nil {
				t.Fatal(err)
			}
			if err := reopened.Commit(t.Context(), testKey, intent.ID); err != nil {
				t.Fatalf("idempotent commit = %v", err)
			}
			entry := readEntry(t, reopened)
			if entry.Pending != nil || entry.Applied == nil || entry.Applied.ID != intent.ID {
				t.Fatalf("failed atomic commit: %+v", entry)
			}
		})
	}
}

type fakeNative struct {
	Marker Marker
	Hash   Digest
}

func TestJournalProcess(t *testing.T) {
	path := os.Getenv("INCUS_JOURNAL_CRASH_DB")
	if path == "" {
		t.Skip("subprocess fixture")
	}
	phase := Phase(os.Getenv("INCUS_JOURNAL_CRASH_PHASE"))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	j, err := Open(ctx, path, testBinding)
	if err != nil {
		t.Fatal(err)
	}
	rev, err := j.Active(ctx)
	if err != nil {
		t.Fatal(err)
	}
	intent := prepare(t, j, request(rev, Create))
	if phase == Prepared {
		os.Exit(94)
	}
	if err := j.Submit(ctx, testKey, intent.ID, func(_ context.Context, operation Intent) (uuid.UUID, error) {
		data, err := json.Marshal(fakeNative{Marker: operation.Marker, Hash: operation.Postcondition})
		if err != nil {
			return uuid.Nil, err
		}
		if err := os.WriteFile(path+".native", data, 0o600); err != nil {
			return uuid.Nil, err
		}
		if phase == Submitting {
			os.Exit(94)
		}
		return operationID, nil
	}); err != nil {
		t.Fatal(err)
	}
	if phase == Verified {
		if err := j.Verify(ctx, testKey, intent.ID, intent.Marker, intent.Postcondition); err != nil {
			t.Fatal(err)
		}
	}
	os.Exit(94)
}

func TestJournalRecoversLostResponseWithoutPersistingNativeData(t *testing.T) {
	j, path, rev := newJournal(t)
	secret := "synthetic-secret-never-on-disk"
	req := request(rev, Create)
	req.Postcondition = Hash([]byte(secret))
	intent := prepare(t, j, req)
	err := j.Submit(t.Context(), testKey, intent.ID, func(context.Context, Intent) (uuid.UUID, error) {
		return operationID, errors.New(secret)
	})
	if !errors.Is(err, ErrUncertain) || strings.Contains(err.Error(), secret) {
		t.Fatalf("unexpected unredacted or successful outcome: %v", err)
	}
	entry := readEntry(t, j)
	if entry.Pending == nil || entry.Pending.Phase != Uncertain || entry.Pending.Operation != operationID {
		t.Fatalf("lost response was not tracked: %+v", entry)
	}
	if err := j.AbandonPrepared(t.Context(), testKey, intent.ID); !errors.Is(err, ErrTransition) {
		t.Fatalf("abandoned an uncertain intent: %v", err)
	}

	foreign := intent.Marker
	foreign.Resource = uuid.New()
	if err := j.Verify(t.Context(), testKey, intent.ID, foreign, intent.Postcondition); !errors.Is(err, ErrUncertain) {
		t.Fatalf("unchanged name with a different marker was accepted: %v", err)
	}
	if err := j.Verify(t.Context(), testKey, intent.ID, intent.Marker, intent.Postcondition); err != nil {
		t.Fatal(err)
	}
	if err := j.Commit(t.Context(), testKey, intent.ID); err != nil {
		t.Fatal(err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(raw), secret) {
		t.Fatalf("raw response persisted or journal unreadable: %v", err)
	}
}

func TestJournalRebuildApprovalIsBoundToCurrentPlan(t *testing.T) {
	j, _, rev := newJournal(t)
	req := request(rev, Create)
	req.Lifecycle = Disposable
	created := prepare(t, j, req)
	if err := j.Submit(t.Context(), req.Key, created.ID, func(context.Context, Intent) (uuid.UUID, error) {
		return operationID, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := j.Verify(t.Context(), req.Key, created.ID, created.Marker, created.Postcondition); err != nil {
		t.Fatal(err)
	}
	if err := j.Commit(t.Context(), req.Key, created.ID); err != nil {
		t.Fatal(err)
	}

	if err := j.RecordPower(t.Context(), req.Key, rev, created.Marker, true); err != nil {
		t.Fatal(err)
	}

	req.Action = Rebuild
	req.Live = Live{Present: true, Marker: created.Marker, Fingerprint: Hash([]byte("previous read"))}
	req.RebuildSubject = Hash([]byte("previous approved native state"))
	req.ConfirmRebuild = RebuildConfirmation(req)
	req.Live.Fingerprint = Hash([]byte("fresh read"))
	req.RebuildSubject = Hash([]byte("changed native state"))
	if _, err := j.Prepare(t.Context(), req); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("stale rebuild confirmation returned %v", err)
	}
	req.ConfirmRebuild = RebuildConfirmation(req)
	intent := prepare(t, j, req)
	if intent.Marker.Resource != created.Marker.Resource || intent.Before != req.Live.Fingerprint {
		t.Fatalf("incorrect rebuild intent %+v", intent)
	}
	if err := j.Submit(t.Context(), req.Key, intent.ID, func(context.Context, Intent) (uuid.UUID, error) {
		return operationID, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := j.Verify(t.Context(), req.Key, intent.ID, intent.Marker, intent.Postcondition); err != nil {
		t.Fatal(err)
	}
	if err := j.Commit(t.Context(), req.Key, intent.ID); err != nil {
		t.Fatal(err)
	}
	entry := readEntry(t, j)
	if err := admitStart(&entry, time.Now(), false); err != nil {
		t.Fatalf("approved rebuild did not re-arm one-shot startup: %v", err)
	}

}

func TestJournalReplansAfterProvenRejection(t *testing.T) {
	j, path, rev := newJournal(t)
	req := request(rev, Create)
	intent := prepare(t, j, req)
	if err := j.Submit(t.Context(), req.Key, intent.ID, func(context.Context, Intent) (uuid.UUID, error) {
		return uuid.Nil, ErrNotSubmitted
	}); !errors.Is(err, ErrNotSubmitted) {
		t.Fatalf("rejected submission returned %v", err)
	}
	if readEntry(t, j).Pending != nil {
		t.Fatal("definitive rejection left a pending intent")
	}
	second := prepare(t, j, req)
	if second.ID == intent.ID {
		t.Fatal("replanning reused the rejected intent")
	}
	if err := j.Submit(t.Context(), req.Key, second.ID, func(context.Context, Intent) (uuid.UUID, error) {
		return operationID, ErrNotSubmitted
	}); !errors.Is(err, ErrUncertain) {
		t.Fatalf("contradictory rejection with a native operation ID returned %v", err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(t.Context(), path, testBinding)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	if err := reopened.ConfirmRejected(t.Context(), req.Key, second.ID, uuid.New(), ""); !errors.Is(err, ErrUncertain) {
		t.Fatalf("rejection of a different operation returned %v", err)
	}
	if err := reopened.ConfirmRejected(t.Context(), req.Key, second.ID, operationID, Hash([]byte("unexpected live state"))); !errors.Is(err, ErrUncertain) {
		t.Fatalf("rejection with a changed precondition returned %v", err)
	}
	if err := reopened.ConfirmRejected(t.Context(), req.Key, second.ID, operationID, ""); err != nil {
		t.Fatal(err)
	}
	if readEntry(t, reopened).Pending != nil {
		t.Fatal("verified rejection did not release intent")
	}
	prepare(t, reopened, req)
}

func TestSnapshotShrinkFenceSurvivesRestart(t *testing.T) {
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
	if _, err := reopened.ActivateSnapshot(ctx, next, strings.Repeat("d", 40), 3); !errors.Is(err, ErrSnapshotShrink) {
		t.Fatalf("unexpected result for a shrinking snapshot: %v", err)
	}
	if _, err := reopened.ActivateSnapshot(ctx, next, accepted, 6); !errors.Is(err, ErrWrongJournal) {
		t.Fatalf("changed size for the same commit was accepted: %v", err)
	}
	active, err := reopened.Active(ctx)
	if err != nil || active != next {
		t.Fatalf("rejected candidate changed the journal: %+v, %v", active, err)
	}
}

func TestJournalPersistsNativeInstanceUUID(t *testing.T) {
	j, _, rev := newJournal(t)
	original := uuid.NewString()
	intent := prepare(t, j, request(rev, Create))
	if err := j.Submit(t.Context(), testKey, intent.ID, func(context.Context, Intent) (uuid.UUID, error) {
		return operationID, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := j.VerifyNative(t.Context(), testKey, intent.ID, intent.Marker, intent.Postcondition, original); err != nil {
		t.Fatal(err)
	}
	if err := j.Commit(t.Context(), testKey, intent.ID); err != nil {
		t.Fatal(err)
	}
	if got := readEntry(t, j).Applied.NativeUUID; got != original {
		t.Fatalf("committed native UUID = %q, want %q", got, original)
	}

	update := request(rev, Update)
	update.Live = Live{Present: true, Marker: intent.Marker, Fingerprint: Hash([]byte("etag")), NativeUUID: uuid.NewString()}
	if _, err := j.Prepare(t.Context(), update); !errors.Is(err, ErrOwnership) {
		t.Fatalf("replacement with copied marker was not fenced: %v", err)
	}
	update.Live.NativeUUID = original
	change := prepare(t, j, update)
	if err := j.Submit(t.Context(), testKey, change.ID, func(context.Context, Intent) (uuid.UUID, error) {
		return operationID, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := j.VerifyNative(t.Context(), testKey, change.ID, change.Marker, change.Postcondition, uuid.NewString()); !errors.Is(err, ErrUncertain) {
		t.Fatalf("replacement readback was not fenced: %v", err)
	}
}
