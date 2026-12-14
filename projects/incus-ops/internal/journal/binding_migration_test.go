package journal

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
)

func TestMigrateServerBindingKeepsEntries(t *testing.T) {
	j, path, rev := newJournal(t)
	recordFixture(t, j, request(rev, Create), uuid.NewString())
	before, err := j.List(t.Context())
	if err != nil || len(before) != 1 {
		t.Fatalf("fixture entries: %v %v", before, err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}

	cluster := testBinding
	cluster.Server = uuid.New()
	otherKey := testBinding
	otherKey.Server = uuid.New()
	if err := MigrateServerBinding(t.Context(), path, otherKey, cluster); !errors.Is(err, ErrWrongJournal) {
		t.Fatalf("migration from another server key: %v", err)
	}
	if err := MigrateServerBinding(t.Context(), path, testBinding, Binding{Controller: uuid.New(), Server: cluster.Server, Source: testBinding.Source}); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("migration changed the controller: %v", err)
	}
	if err := MigrateServerBinding(t.Context(), path, testBinding, cluster); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(t.Context(), path, testBinding); !errors.Is(err, ErrWrongJournal) {
		t.Fatalf("the old key binding still opens the journal: %v", err)
	}
	migrated, err := Open(t.Context(), path, cluster)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = migrated.Close() }()
	active, err := migrated.Active(t.Context())
	after, listErr := migrated.List(t.Context())
	if err != nil || listErr != nil || active != rev || len(after) != 1 || after[0].Key != before[0].Key ||
		after[0].Applied == nil || after[0].Applied.Marker != before[0].Applied.Marker {
		t.Fatalf("migration lost journal state: %v %v %+v", err, listErr, after)
	}
	if migrated.Binding() != cluster {
		t.Fatalf("binding %v", migrated.Binding())
	}
}

// A cluster journal keeps its member enrollment when the binding migrates.
func TestMigrateServerBindingKeepsClusterEnrollment(t *testing.T) {
	path := filepath.Join(t.TempDir(), "journal.db")
	members := clusterMigration().Members
	j, err := InitializeCluster(t.Context(), path, testBinding, members)
	if err != nil {
		t.Fatal(err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	cluster := testBinding
	cluster.Server = uuid.New()
	if err := VerifyBinding(t.Context(), path, cluster); !errors.Is(err, ErrWrongJournal) {
		t.Fatalf("verified the journal under another binding: %v", err)
	}
	if err := VerifyBinding(t.Context(), path, testBinding); err != nil {
		t.Fatal(err)
	}
	for range 2 { // the second run finds the journal migrated and keeps it
		if err := MigrateServerBinding(t.Context(), path, testBinding, cluster); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := OpenCluster(t.Context(), path, testBinding, members); !errors.Is(err, ErrWrongJournal) {
		t.Fatalf("old key binding still opens: %v", err)
	}
	migrated, err := OpenCluster(t.Context(), path, cluster, members)
	if err != nil {
		t.Fatal(err)
	}
	if err := migrated.Close(); err != nil {
		t.Fatal(err)
	}
}
