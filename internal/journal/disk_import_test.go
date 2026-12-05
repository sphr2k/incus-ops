package journal

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestDiskImportSurvivesProcessRestart(t *testing.T) {
	ctx := t.Context()
	store, path, rev := newJournal(t)
	source := Hash([]byte("source"))
	fingerprint := Hash([]byte("native fingerprint"))
	id, err := store.SubmitDiskImport(ctx, rev, source, fingerprint, func(ctx context.Context) (uuid.UUID, error) {
		pending, err := store.PendingDiskImport(ctx, source)
		if err != nil || pending.Fingerprint != fingerprint {
			t.Errorf("before dispatch: %+v, %v", pending, err)
		}
		return operationID, nil
	})
	if err != nil || id != operationID {
		t.Fatalf("submit = %v, %v", id, err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(ctx, path, testBinding)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	pending, err := reopened.PendingDiskImport(ctx, source)
	if err != nil || pending != (DiskImport{Fingerprint: fingerprint, Operation: operationID}) {
		t.Fatalf("after reopening: %+v, %v", pending, err)
	}
	next, err := reopened.Activate(ctx, rev, strings.Repeat("b", 40))
	if err != nil {
		t.Fatal(err)
	}
	if err := reopened.ConfirmDiskImport(ctx, rev, source, fingerprint); !errors.Is(err, ErrStale) {
		t.Fatalf("stale revision accepted: %v", err)
	}
	if err := reopened.ConfirmDiskImport(ctx, next, source, fingerprint); err != nil {
		t.Fatal(err)
	}
	result, err := reopened.StagedImage(ctx, source)
	if err != nil || result != fingerprint {
		t.Fatalf("confirmed fingerprint: %s, %v", result, err)
	}
	pending, err = reopened.PendingDiskImport(ctx, source)
	if err != nil || pending != (DiskImport{}) {
		t.Fatalf("confirmed import still pending: %+v, %v", pending, err)
	}
}
