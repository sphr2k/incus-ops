package journal

import (
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
)

func TestFinalizeAbsentInstance(t *testing.T) {
	j, path, initial := newJournal(t)
	ctx := t.Context()
	set := pruneSnapshot(t, true, false)
	active, err := j.ActivateDesiredSnapshot(ctx, initial, initial.Commit, set, nil)
	if err != nil {
		t.Fatal(err)
	}
	key := manifest.Identity{Kind: manifest.InstanceKind, Project: set.ProjectName(), Name: "prune-fixture"}
	req := request(active, Create)
	req.Key = key
	marker := recordFixture(t, j, req, uuid.NewString())
	get := func(j *Journal) Entry {
		t.Helper()
		entry, err := j.Get(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		return entry
	}
	finalize := func(j *Journal, entry Entry, rev Revision) error {
		return j.FinalizeAbsentInstance(ctx, entry, rev, policy.Ack{}, 0)
	}
	if err := finalize(j, get(j), active); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("desired entry: %v", err)
	}
	next, err := j.ActivateDesiredSnapshot(ctx, active, revisionTwo, pruneSnapshot(t, false, false), nil)
	if err != nil {
		t.Fatal(err)
	}
	before := get(j)
	if err := j.Retain(ctx, key, next, marker); err != nil {
		t.Fatal(err)
	}
	settled := get(j)
	if err := finalize(j, before, next); !errors.Is(err, ErrStale) {
		t.Fatalf("changed entry: %v", err)
	}
	if err := finalize(j, settled, active); !errors.Is(err, ErrStale) {
		t.Fatalf("changed revision: %v", err)
	}
	for range 2 {
		if err := finalize(j, settled, next); err != nil {
			t.Fatal(err)
		}
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(ctx, path, testBinding)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	view, err := reopened.Readback(ctx)
	if err != nil || len(view.Entries) != 0 || view.Revision != next {
		t.Fatalf("unexpected durable state: %+v, %v", view, err)
	}
}
