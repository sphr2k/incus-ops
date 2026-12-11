package journal

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

var (
	migrationOriginal = manifest.MemberEnrollment{Name: "node-a", ID: uuid.MustParse("aaaaaaaa-0000-4000-8000-000000000001")}
	migrationAdded    = manifest.MemberEnrollment{Name: "node-b", ID: uuid.MustParse("bbbbbbbb-0000-4000-8000-000000000002")}
	migrationVolume   = manifest.Identity{Kind: manifest.StorageVolumeKind, Project: "sandbox", Pool: "local", Name: "data"}
)

func clusterMigration() ClusterMigration {
	return ClusterMigration{Members: []manifest.MemberEnrollment{migrationOriginal, migrationAdded}, Original: migrationOriginal.Name, Pools: []string{"local"}}
}

// standaloneFixture is a populated standalone journal: two revisions, a
// desired snapshot, an applied instance with its native incarnation, a
// pending intent, a retired intent, an applied local volume and a prune
// target whose incarnation is already gone.
type standaloneFixture struct {
	path     string
	active   Revision
	instance Entry
	volume   Entry
}

func newStandaloneFixture(t *testing.T, extraVolumes ...manifest.Identity) standaloneFixture {
	t.Helper()
	ctx := t.Context()
	j, path, first := newJournal(t)
	set, err := manifest.Decode("sandbox", strings.NewReader(`---
{apiVersion: "incus-ops.io/v1alpha1", kind: Instance, metadata: {name: demo-app}, spec: {incus: {type: container}}}
---
{apiVersion: "incus-ops.io/v1alpha1", kind: StorageVolume, metadata: {name: data}, spec: {pool: local}}
`))
	if err != nil {
		t.Fatal(err)
	}
	active, err := j.ActivateDesiredSnapshot(ctx, first, revisionTwo, set, nil)
	if err != nil {
		t.Fatal(err)
	}
	marked := func(name string) Live {
		return Live{Present: true, Fingerprint: Hash([]byte("etag " + name)),
			Marker: Marker{Controller: testBinding.Controller, Source: testBinding.Source, Resource: uuid.New(), Desired: Hash([]byte(name))}}
	}
	live := marked("instance")
	live.NativeUUID = uuid.NewString()
	if err := j.RecoverApplied(ctx, testKey, active, live, nil, Hash([]byte("post")), "", Persistent); err != nil {
		t.Fatal(err)
	}
	if err := j.editEntry(ctx, testKey, func(entry *Entry) error {
		entry.Pending = &Intent{ID: uuid.New(), NativeUUID: live.NativeUUID, Revision: active, Action: Update, Phase: Prepared,
			Marker: live.Marker, Postcondition: Hash([]byte("next")), Lifecycle: Persistent}
		entry.RetiredIntents = []RetiredIntent{{IntentID: uuid.New(), Operation: uuid.New(), Revision: first, SettledAt: active,
			Action: Create, Phase: Uncertain, Marker: live.Marker}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, key := range append([]manifest.Identity{migrationVolume}, extraVolumes...) {
		if err := j.RecoverApplied(ctx, key, active, marked(key.Name), nil, Hash([]byte("post")), "", Persistent); err != nil {
			t.Fatal(err)
		}
	}
	gone := PruneTarget{Key: manifest.Identity{Kind: manifest.InstanceKind, Project: "sandbox", Name: "removed"}, Resource: uuid.New(), NativeUUID: uuid.NewString()}
	if err := j.modify(ctx, newDocument(headerID, document{}), func(d *document) error {
		d.Header.PruneEnabled, d.Header.PruneTargets = true, []PruneTarget{gone}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	fixture := standaloneFixture{path: path, active: active, instance: readEntry(t, j)}
	if fixture.volume, err = j.Get(ctx, migrationVolume); err != nil {
		t.Fatal(err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	return fixture
}

func fileBytes(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestMigrateToClusterAssignsEveryStandaloneRecordToTheOriginalMember(t *testing.T) {
	ctx := t.Context()
	fixture := newStandaloneFixture(t)
	j, migrated, err := OpenOrMigrateCluster(ctx, fixture.path, testBinding, clusterMigration())
	if err != nil || !migrated {
		t.Fatalf("migration = %v, %v", migrated, err)
	}
	t.Cleanup(func() { _ = j.Close() })
	original := migrationOriginal.ID.String()

	revision, snapshot, err := j.ActiveSnapshot(ctx)
	if err != nil || revision != fixture.active {
		t.Fatalf("revision fence changed: %+v, %v", revision, err)
	}
	if _, err := j.Activate(ctx, revision, revisionOne); !errors.Is(err, ErrRegression) {
		t.Fatalf("retired revision accepted after migration: %v", err)
	}
	set, err := j.DecodeSnapshot(snapshot)
	if err != nil || len(set.Instances) != 1 || len(set.StorageVolumes) != 1 ||
		set.Instances[0].Spec.Placement.Member != migrationOriginal.Name || set.StorageVolumes[0].Spec.Placement.Member != migrationOriginal.Name {
		t.Fatalf("snapshot not placed on the original member: %+v, %v", set, err)
	}

	instance, err := j.Get(ctx, testKey)
	if err != nil {
		t.Fatal(err)
	}
	before := fixture.instance
	if instance.Applied == nil || instance.Applied.Member != original || instance.Applied.ID != before.Applied.ID ||
		instance.Applied.Marker != before.Applied.Marker || instance.Applied.NativeUUID != before.Applied.NativeUUID ||
		instance.Applied.Revision != before.Applied.Revision {
		t.Fatalf("applied instance record not kept on the original member: %+v", instance.Applied)
	}
	if instance.Pending == nil || instance.Pending.Member != original || instance.Pending.ID != before.Pending.ID || instance.Pending.Phase != Prepared {
		t.Fatalf("pending intent not kept on the original member: %+v", instance.Pending)
	}
	if len(instance.RetiredIntents) != 1 || instance.RetiredIntents[0].Member != original ||
		instance.RetiredIntents[0].IntentID != before.RetiredIntents[0].IntentID || instance.RetiredIntents[0].Revision != before.RetiredIntents[0].Revision {
		t.Fatalf("retired intent not kept on the original member: %+v", instance.RetiredIntents)
	}

	if _, err := j.Get(ctx, migrationVolume); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("unplaced volume key still readable: %v", err)
	}
	placed := migrationVolume
	placed.Member = original
	volume, err := j.Get(ctx, placed)
	if err != nil || volume.Applied == nil || volume.Applied.Marker != fixture.volume.Applied.Marker || volume.Applied.Member != "" {
		t.Fatalf("volume ownership not keyed by the original enrollment: %+v, %v", volume.Applied, err)
	}
	placed.Member = migrationAdded.ID.String()
	if other, err := j.Get(ctx, placed); err != nil || other.Applied != nil {
		t.Fatalf("volume ownership leaked to the added member: %+v, %v", other.Applied, err)
	}

	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, fixture.path, testBinding); !errors.Is(err, ErrWrongJournal) {
		t.Fatalf("migrated journal still opens standalone: %v", err)
	}
	backup, err := Open(ctx, fixture.path+clusterMigrationBackup, testBinding)
	if err != nil {
		t.Fatalf("standalone journal not kept: %v", err)
	}
	t.Cleanup(func() { _ = backup.Close() })
	if kept, err := backup.Get(ctx, testKey); err != nil || kept.Applied == nil || kept.Applied.Member != "" {
		t.Fatalf("kept standalone journal changed: %+v, %v", kept.Applied, err)
	}
	if _, err := os.Stat(fixture.path + clusterMigrationTemp); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("migration left its temporary journal: %v", err)
	}
}

func TestMigrateToClusterSecondRunLeavesTheClusterJournalUnchanged(t *testing.T) {
	ctx := t.Context()
	fixture := newStandaloneFixture(t)
	if err := MigrateToCluster(ctx, fixture.path, testBinding, clusterMigration()); err != nil {
		t.Fatal(err)
	}
	migrated := fileBytes(t, fixture.path)
	if err := MigrateToCluster(ctx, fixture.path, testBinding, clusterMigration()); err != nil {
		t.Fatalf("second run failed: %v", err)
	}
	j, again, err := OpenOrMigrateCluster(ctx, fixture.path, testBinding, clusterMigration())
	if err != nil || again {
		t.Fatalf("second open migrated again: %v, %v", again, err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(fileBytes(t, fixture.path), migrated) {
		t.Fatal("second run changed the cluster journal")
	}
}

func TestMigrateToClusterFailsWithoutChangeOnAmbiguousRecords(t *testing.T) {
	outsidePools := manifest.Identity{Kind: manifest.StorageVolumeKind, Project: "sandbox", Pool: "scratch", Name: "orphan"}
	cases := []struct {
		name   string
		extra  []manifest.Identity
		edit   func(t *testing.T, path string)
		config func(*ClusterMigration)
	}{
		{name: "volume record in a pool the original member has not approved", extra: []manifest.Identity{outsidePools}},
		{name: "outstanding prune authorization", edit: func(t *testing.T, path string) {
			j, err := Open(t.Context(), path, testBinding)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = j.Close() }()
			entry := readEntry(t, j)
			if err := j.modify(t.Context(), newDocument(headerID, document{}), func(d *document) error {
				d.Header.PruneTargets = append(d.Header.PruneTargets, PruneTarget{Key: testKey, Resource: entry.Applied.Marker.Resource, NativeUUID: entry.Applied.NativeUUID})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "original member not enrolled", config: func(m *ClusterMigration) { m.Original = "node-c" }},
		{name: "original member without approved pools", config: func(m *ClusterMigration) { m.Pools = nil }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			fixture := newStandaloneFixture(t, tc.extra...)
			if tc.edit != nil {
				tc.edit(t, fixture.path)
			}
			migration := clusterMigration()
			if tc.config != nil {
				tc.config(&migration)
			}
			before := fileBytes(t, fixture.path)
			if _, _, err := OpenOrMigrateCluster(ctx, fixture.path, testBinding, migration); !errors.Is(err, ErrClusterMigration) {
				t.Fatalf("ambiguous journal migrated: %v", err)
			}
			if !bytes.Equal(fileBytes(t, fixture.path), before) {
				t.Fatal("failed migration changed the journal")
			}
			for _, suffix := range []string{clusterMigrationTemp, clusterMigrationBackup} {
				if _, err := os.Stat(fixture.path + suffix); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("failed migration left %s: %v", suffix, err)
				}
			}
			j, err := Open(ctx, fixture.path, testBinding)
			if err != nil {
				t.Fatalf("standalone journal unusable after a failed migration: %v", err)
			}
			_ = j.Close()
		})
	}
}

func TestMigrateToClusterRejectsAJournalOfAnotherEnrollment(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "journal.db")
	j, err := InitializeCluster(ctx, path, testBinding, []manifest.MemberEnrollment{{Name: "node-a", ID: uuid.New()}})
	if err != nil {
		t.Fatal(err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	before := fileBytes(t, path)
	if _, _, err := OpenOrMigrateCluster(ctx, path, testBinding, clusterMigration()); !errors.Is(err, ErrWrongJournal) {
		t.Fatalf("foreign cluster journal accepted: %v", err)
	}
	if !bytes.Equal(fileBytes(t, path), before) {
		t.Fatal("foreign cluster journal changed")
	}
}
