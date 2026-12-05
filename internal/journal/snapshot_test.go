package journal

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

func volumeSnapshot(t *testing.T, names ...string) manifest.Set {
	t.Helper()
	var input strings.Builder
	for _, name := range names {
		_, _ = fmt.Fprintf(&input, `---
{apiVersion: "incus-ops.io/v1alpha1",kind: "StorageVolume",metadata: {name: "%s"},spec: {pool: "local"}}
`, name)
	}
	set, err := manifest.Decode("sandbox", strings.NewReader(input.String()))
	if err != nil {
		t.Fatal(err)
	}
	return set
}

func TestActiveSnapshotReopensAndRejectedCandidatesPreserveIt(t *testing.T) {
	ctx := t.Context()
	j, path, active := newJournal(t)
	if previous, data, err := j.ActiveSnapshot(ctx); err != nil || previous != active || len(data) != 0 {
		t.Fatalf("legacy journal snapshot: %+v, %v", previous, err)
	}
	set := volumeSnapshot(t, "one", "two", "three")
	stored, err := j.ActivateDesiredSnapshot(ctx, active, active.Commit, set, nil)
	if err != nil || stored != active {
		t.Fatalf("backfill changed the active revision: %+v, %v", stored, err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(ctx, path, testBinding)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })

	revision, before, err := reopened.ActiveSnapshot(ctx)
	if err != nil || revision != active || len(before) == 0 {
		t.Fatalf("snapshot did not survive reopen: %+v, %v", revision, err)
	}
	if err := reopened.CheckDesiredSnapshot(ctx, active, revisionTwo, volumeSnapshot(t, "one"), nil); !errors.Is(err, ErrSnapshotShrink) {
		t.Fatalf("snapshot shrink preflight returned %v", err)
	}
	if err := reopened.CheckDesiredSnapshot(ctx, active, revisionTwo, set, nil); err != nil {
		t.Fatalf("valid candidate preflight returned %v", err)
	}
	if _, err := reopened.ActivateDesiredSnapshot(ctx, active, revisionTwo, volumeSnapshot(t, "one"), nil); !errors.Is(err, ErrSnapshotShrink) {
		t.Fatalf("snapshot shrink returned %v", err)
	}
	if _, err := reopened.ActivateDesiredSnapshot(ctx, active, active.Commit, volumeSnapshot(t, "one", "two", "changed"), nil); !errors.Is(err, ErrWrongJournal) {
		t.Fatalf("changed snapshot for the same commit returned %v", err)
	}
	revision, after, err := reopened.ActiveSnapshot(ctx)
	if err != nil || revision != active || !bytes.Equal(before, after) {
		t.Fatalf("a rejected candidate changed the stored revision or resources: %+v, %v", revision, err)
	}
	after[0] = '!'
	if _, data, err := reopened.ActiveSnapshot(ctx); err != nil || !bytes.Equal(data, before) {
		t.Fatal("mutating returned bytes changed the journal")
	}
	set = volumeSnapshot(t, "one", "two", "replaced")
	next, err := reopened.ActivateDesiredSnapshot(ctx, active, revisionTwo, set, nil)
	if err != nil || next.Generation != active.Generation+1 {
		t.Fatalf("advance returned %+v, %v", next, err)
	}
	revision, data, err := reopened.ActiveSnapshot(ctx)
	got, decodeErr := manifest.DecodeSnapshot(data)
	if err != nil || decodeErr != nil || revision != next || len(got.StorageVolumes) != 3 || got.StorageVolumes[2].Metadata.Name != "replaced" {
		t.Fatalf("the new revision and snapshot did not advance together: %+v, %v, %v", revision, err, decodeErr)
	}
}

func TestOpenRejectsInvalidPersistedSnapshot(t *testing.T) {
	ctx := t.Context()
	j, path, active := newJournal(t)
	if _, err := j.ActivateDesiredSnapshot(ctx, active, active.Commit, volumeSnapshot(t, "one"), nil); err != nil {
		t.Fatal(err)
	}
	j.mu.Lock()
	err := j.modify(ctx, newDocument(headerID, document{}), func(doc *document) error {
		doc.Header.SnapshotSize++
		return nil
	})
	j.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	if reopened, err := Open(ctx, path, testBinding); !errors.Is(err, ErrWrongJournal) {
		if reopened != nil {
			_ = reopened.Close()
		}
		t.Fatalf("mismatched snapshot count returned %v", err)
	}
}
