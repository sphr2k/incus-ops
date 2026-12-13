package engine

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/journal"
)

// A journal bound to the server key migrates to the cluster ID once. After
// that, a TLS key rotation with updated trust keeps the journal, and a
// different cluster ID fails closed.
func TestClusterJournalSurvivesKeyRotation(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "journal.db")
	oldKey := journal.Binding{Controller: uuid.New(), Server: uuid.New(), Source: uuid.New()}
	legacy, err := journal.Initialize(ctx, path, oldKey)
	if err != nil {
		t.Fatal(err)
	}
	revision, err := legacy.Activate(ctx, journal.Revision{}, strings.Repeat("a", 40))
	if err != nil {
		t.Fatal(err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}
	cluster, otherCluster := uuid.New(), uuid.New()
	rotated := oldKey
	rotated.Server = uuid.New()

	// Migration needs the key the journal is bound to.
	if _, err := openClusterBoundJournal(ctx, Config{JournalPath: path}, rotated, cluster); !errors.Is(err, journal.ErrWrongJournal) {
		t.Fatalf("migrated a journal bound to another server key: %v", err)
	}
	store, err := openClusterBoundJournal(ctx, Config{JournalPath: path}, oldKey, cluster)
	if err != nil {
		t.Fatal(err)
	}
	if active, err := store.Active(ctx); err != nil || active != revision || store.Binding().Server != cluster {
		t.Fatalf("migration lost the active revision: %v %v", active, err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	store, err = openClusterBoundJournal(ctx, Config{JournalPath: path}, rotated, cluster)
	if err != nil {
		t.Fatalf("key rotation broke the cluster-bound journal: %v", err)
	}
	if active, err := store.Active(ctx); err != nil || active != revision {
		t.Fatalf("key rotation lost the active revision: %v %v", active, err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	for _, key := range []journal.Binding{oldKey, rotated} {
		if _, err := openClusterBoundJournal(ctx, Config{JournalPath: path}, key, otherCluster); !errors.Is(err, journal.ErrWrongJournal) {
			t.Fatalf("opened the journal for another cluster: %v", err)
		}
	}
}

func TestInitializedJournalBindsTheClusterID(t *testing.T) {
	path := filepath.Join(t.TempDir(), "journal.db")
	key := journal.Binding{Controller: uuid.New(), Server: uuid.New(), Source: uuid.New()}
	cluster := uuid.New()
	store, err := openClusterBoundJournal(t.Context(), Config{JournalPath: path, InitializeJournal: true}, key, cluster)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	if store.Binding().Server != cluster || store.Binding().Controller != key.Controller || store.Binding().Source != key.Source {
		t.Fatalf("binding %+v", store.Binding())
	}
}
