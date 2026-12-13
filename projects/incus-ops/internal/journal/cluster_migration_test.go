package journal

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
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
// desired snapshot with a bound instance, an applied instance with its native
// incarnation, a broker policy with DNS grants, a refresh claim, a launch
// record, a staged image, a disk import, a pending and a retired intent, an
// applied local volume and a prune target whose incarnation is already gone.
type standaloneFixture struct {
	path     string
	active   Revision
	header   *header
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
	active, err := j.ActivateDesiredSnapshot(ctx, first, revisionTwo, set, []manifest.Identity{testKey})
	if err != nil {
		t.Fatal(err)
	}
	marked := func(name string) Live {
		return Live{Present: true, Fingerprint: Hash([]byte("etag " + name)),
			Marker: Marker{Controller: testBinding.Controller, Source: testBinding.Source, Resource: uuid.New(), Desired: Hash([]byte(name))}}
	}
	live := marked("instance")
	live.NativeUUID = uuid.NewString()
	if err := j.editEntry(ctx, testKey, func(entry *Entry) error {
		entry.Applied = &Applied{ID: uuid.New(), Revision: active, Marker: live.Marker,
			NativeUUID: live.NativeUUID, Postcondition: Hash([]byte("post")), Lifecycle: Persistent}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	grant := policy.Binding{Project: testKey.Project, Instance: testKey.Name, ResourceID: live.Marker.Resource,
		Provider: policy.Doppler, Env: map[string]string{"APP_KEY": "FIXTURE_ONE"}, RefreshInterval: time.Minute}
	dns := map[string]policy.DNSGrant{"public": {ZoneID: strings.Repeat("a", 32), Token: policy.Projection{Key: "token",
		Source: policy.ProviderSource{LocalFile: &policy.LocalSource{Volume: "ops-credentials", Directory: "dns"}}}}}
	// Two generations, so the inherited high-water lies above generation 1.
	epoch := uuid.New()
	if _, err := j.PreparePolicyWithCredentials(ctx, active, epoch, []policy.Binding{grant}, nil, dns); err != nil {
		t.Fatal(err)
	}
	grant.Env = map[string]string{"APP_KEY": "FIXTURE_TWO"}
	pub, err := j.PreparePolicyWithCredentials(ctx, active, epoch, []policy.Binding{grant}, nil, dns)
	if err != nil || pub.Revision.Generation != 2 {
		t.Fatalf("fixture policy generation: %+v, %v", pub.Revision, err)
	}
	bundle, err := policy.DecodeBundle(pub.Data)
	if err != nil || len(bundle.Bundle.Bindings) != 1 {
		t.Fatalf("fixture policy: %v", err)
	}
	binding := bundle.Bundle.Bindings[0].ID
	if _, err := j.PrepareRefreshClaim(ctx, active, binding, pub.Revision, uuid.New(), uuid.New(), uuid.New(), policy.ActivationRestart); err != nil {
		t.Fatal(err)
	}
	if err := j.RecordLaunch(ctx, testKey, active, pub.Revision, Launch{ResourceID: live.Marker.Resource, BindingID: binding,
		Generation: pub.Revision.Generation, Contract: Hash([]byte("contract")), Origin: Hash([]byte("origin"))}); err != nil {
		t.Fatal(err)
	}
	if err := j.RecordStagedImage(ctx, active, Hash([]byte("image source")), Hash([]byte("image native"))); err != nil {
		t.Fatal(err)
	}
	if err := j.ReserveDiskImport(ctx, active, Hash([]byte("disk source")), Hash([]byte("disk native"))); err != nil {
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
		if err := j.editEntry(ctx, key, func(entry *Entry) error {
			entry.Applied = &Applied{ID: uuid.New(), Revision: active, Marker: marked(key.Name).Marker,
				Postcondition: Hash([]byte("post")), Lifecycle: Persistent}
			return nil
		}); err != nil {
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
	if fixture.header, _, err = j.export(ctx); err != nil {
		t.Fatal(err)
	}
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

func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	items, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, item := range items {
		names = append(names, item.Name())
	}
	return names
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
	if instance.Launch == nil || *instance.Launch != *before.Launch {
		t.Fatalf("launch record not kept: %+v", instance.Launch)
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

	// The rewritten snapshot is the placement predecessor of the first
	// cluster revision: the same placement activates, a move does not.
	clusterRevision := func(volumeMember string) manifest.Set {
		t.Helper()
		next, err := manifest.DecodeCluster("sandbox", []string{migrationOriginal.Name, migrationAdded.Name}, strings.NewReader(`---
{apiVersion: "incus-ops.io/v1alpha1", kind: Instance, metadata: {name: demo-app}, spec: {incus: {type: container}, placement: {member: node-a}}}
---
{apiVersion: "incus-ops.io/v1alpha1", kind: StorageVolume, metadata: {name: data}, spec: {pool: local, placement: {member: `+volumeMember+`}}}
`))
		if err != nil {
			t.Fatal(err)
		}
		return next
	}
	if _, err := j.ActivateDesiredSnapshot(ctx, revision, strings.Repeat("c", 40), clusterRevision(migrationAdded.Name), nil); !errors.Is(err, ErrPlacementTransition) {
		t.Fatalf("first cluster revision moved a migrated volume: %v", err)
	}
	if _, err := j.ActivateDesiredSnapshot(ctx, revision, strings.Repeat("c", 40), clusterRevision(migrationOriginal.Name), nil); err != nil {
		t.Fatalf("first cluster revision with the migrated placement rejected: %v", err)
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

func TestMigrateToClusterMovesTheBrokerPolicyClaimsAndHeaderRecordsToTheOriginalMember(t *testing.T) {
	ctx := t.Context()
	fixture := newStandaloneFixture(t)
	j, _, err := OpenOrMigrateCluster(ctx, fixture.path, testBinding, clusterMigration())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = j.Close() })
	after, _, err := j.export(ctx)
	if err != nil {
		t.Fatal(err)
	}
	before := fixture.header
	inherited, err := j.MemberPolicy(ctx, migrationOriginal.ID)
	if err != nil || before.Policy == nil || inherited.Source != before.Policy.Source || inherited.Revision != before.Policy.Revision || !bytes.Equal(inherited.Data, before.Policy.Data) {
		t.Fatalf("broker policy not inherited byte for byte by the original member: %+v, %v", inherited.Revision, err)
	}
	if added, err := j.MemberPolicy(ctx, migrationAdded.ID); err != nil || added.Revision.Valid() {
		t.Fatalf("added member inherited a policy: %+v, %v", added.Revision, err)
	}
	if after.Policy != nil || after.OriginalMember != migrationOriginal.ID {
		t.Fatalf("standalone policy left beside the member policy: %+v", after.Policy)
	}
	same := func(a, b document) bool {
		ok, err := sameContent(a, b)
		return err == nil && ok
	}
	for name, kept := range map[string]bool{
		"refresh claims": same(document{Header: &header{RefreshClaims: before.RefreshClaims}}, document{Header: &header{RefreshClaims: after.RefreshClaims}}),
		"bound":          slices.Equal(before.Bound, after.Bound),
		"images":         same(document{Header: &header{Images: before.Images}}, document{Header: &header{Images: after.Images}}),
		"disk imports":   same(document{Header: &header{DiskImports: before.DiskImports}}, document{Header: &header{DiskImports: after.DiskImports}}),
	} {
		if !kept {
			t.Errorf("%s changed in migration", name)
		}
	}
	if len(before.RefreshClaims) != 1 || len(before.Bound) != 1 || len(before.Images) != 1 || len(before.DiskImports) != 1 {
		t.Fatal("fixture lacks header records")
	}
	// The original broker's reads see the inherited policy.
	if prepared, err := j.PreparedPolicy(ctx, before.Policy.Revision.Epoch); err != nil || prepared.Revision != before.Policy.Revision {
		t.Fatalf("original broker policy read did not return the inherited policy: %+v, %v", prepared.Revision, err)
	}
	// The inherited high-water rejects an older generation of the same epoch.
	snapshot, err := policy.DecodeBundle(before.Policy.Data)
	if err != nil {
		t.Fatal(err)
	}
	older := snapshot.Bundle
	older.Generation = before.Policy.Revision.Generation - 1
	data, revision, err := older.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if err := j.StageMemberPolicy(ctx, migrationOriginal.ID, PolicyPublication{Source: fixture.active, Revision: revision, Data: data}); !errors.Is(err, ErrRegression) {
		t.Fatalf("original member accepted an older generation: %v", err)
	}
	if err := j.StageMemberPolicy(ctx, migrationOriginal.ID, inherited); err != nil {
		t.Fatalf("original member rejected its inherited policy with DNS grants: %v", err)
	}
	// The policy writer continues the inherited generation of the original
	// member instead of restarting a standalone policy.
	continued, err := j.PreparePolicy(ctx, fixture.active, before.Policy.Revision.Epoch, nil)
	if err != nil || continued.Revision.Epoch != before.Policy.Revision.Epoch || continued.Revision.Generation != before.Policy.Revision.Generation+1 {
		t.Fatalf("policy writer did not continue the inherited generation: %+v, %v", continued.Revision, err)
	}
	if stored, err := j.MemberPolicy(ctx, migrationOriginal.ID); err != nil || stored.Revision != continued.Revision {
		t.Fatalf("continued policy not stored as the original member's: %+v, %v", stored.Revision, err)
	}
	if after, _, err := j.export(ctx); err != nil || after.Policy != nil {
		t.Fatalf("a standalone policy reappeared beside the member policy: %v", err)
	}
	if err := j.PublishPreparedPolicy(ctx, continued, func(PolicyPublication) error { return nil }); err != nil {
		t.Fatalf("original broker could not publish its continued policy: %v", err)
	}
}

func TestClusterPolicyWriterNeedsAnOriginalMember(t *testing.T) {
	ctx := t.Context()
	j, err := InitializeCluster(ctx, filepath.Join(t.TempDir(), "journal.db"), testBinding, clusterMigration().Members)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = j.Close() })
	if _, err := j.PreparePolicy(ctx, Revision{Commit: revisionOne, Generation: 1}, uuid.New(), nil); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("policy writer accepted on a cluster journal without an original member: %v", err)
	}
}

func TestMigrateToClusterDisablesPruneInTheStoredSnapshotSoTheNextRevisionActivates(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "journal.db")
	j, err := Initialize(ctx, path, testBinding)
	if err != nil {
		t.Fatal(err)
	}
	pruning := pruneSnapshot(t, true, true)
	if !pruning.PruneEnabled() {
		t.Fatal("fixture does not prune")
	}
	active, err := j.ActivateDesiredSnapshot(ctx, Revision{}, revisionOne, pruning, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	migration := clusterMigration()
	for _, volume := range pruning.StorageVolumes {
		if !slices.Contains(migration.Pools, volume.Spec.Pool) {
			migration.Pools = append(migration.Pools, volume.Spec.Pool)
		}
	}
	j, migrated, err := OpenOrMigrateCluster(ctx, path, testBinding, migration)
	if err != nil || !migrated {
		t.Fatalf("pruning journal not migrated: %v", err)
	}
	t.Cleanup(func() { _ = j.Close() })
	_, data, err := j.ActiveSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := j.DecodeSnapshot(data)
	if err != nil || stored.PruneEnabled() {
		t.Fatalf("stored snapshot still prunes: %v", err)
	}
	next := pruneSnapshot(t, true, false)
	for i := range next.Instances {
		next.Instances[i].Spec.Placement = &manifest.Placement{Member: migrationOriginal.Name}
	}
	for i := range next.StorageVolumes {
		next.StorageVolumes[i].Spec.Placement = &manifest.Placement{Member: migrationOriginal.Name}
	}
	if _, err := j.ActivateDesiredSnapshot(ctx, active, revisionTwo, next, nil); err != nil {
		t.Fatalf("next revision cannot activate after migration: %v", err)
	}
}

func TestMigrateToClusterFailsWithoutChangeWhenTheActiveRevisionHasNoStoredSnapshot(t *testing.T) {
	ctx := t.Context()
	j, path, _ := newJournal(t)
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	before := fileBytes(t, path)
	if _, _, err := OpenOrMigrateCluster(ctx, path, testBinding, clusterMigration()); !errors.Is(err, ErrClusterMigration) || !strings.Contains(err.Error(), "no stored snapshot") {
		t.Fatalf("legacy journal without a snapshot migrated: %v", err)
	}
	if !bytes.Equal(fileBytes(t, path), before) || len(dirNames(t, filepath.Dir(path))) != 1 {
		t.Fatal("failed migration changed the journal directory")
	}
}

func TestMigrateToClusterSecondRunLeavesTheClusterJournalUnchanged(t *testing.T) {
	ctx := t.Context()
	fixture := newStandaloneFixture(t)
	if _, err := MigrateToCluster(ctx, fixture.path, testBinding, clusterMigration()); err != nil {
		t.Fatal(err)
	}
	migrated := fileBytes(t, fixture.path)
	report, err := MigrateToCluster(ctx, fixture.path, testBinding, clusterMigration())
	if err != nil || !report.AlreadyCluster {
		t.Fatalf("second run = %+v, %v", report, err)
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

func TestOpenOrMigrateClusterNamesAChangedEnrollmentAfterMigration(t *testing.T) {
	ctx := t.Context()
	fixture := newStandaloneFixture(t)
	if _, err := MigrateToCluster(ctx, fixture.path, testBinding, clusterMigration()); err != nil {
		t.Fatal(err)
	}
	changed := clusterMigration()
	changed.Members = []manifest.MemberEnrollment{migrationOriginal, {Name: "node-c", ID: uuid.New()}}
	_, _, err := OpenOrMigrateCluster(ctx, fixture.path, testBinding, changed)
	if !errors.Is(err, ErrEnrollmentChanged) || !errors.Is(err, ErrWrongJournal) || !strings.Contains(err.Error(), "added: [node-c]") || !strings.Contains(err.Error(), "removed: [node-b]") {
		t.Fatalf("changed enrollment not named: %v", err)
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
	if _, _, err := OpenOrMigrateCluster(ctx, path, testBinding, clusterMigration()); !errors.Is(err, ErrEnrollmentChanged) {
		t.Fatalf("foreign cluster journal accepted: %v", err)
	}
	if !bytes.Equal(fileBytes(t, path), before) {
		t.Fatal("foreign cluster journal changed")
	}
}

func TestDryRunClusterMigrationReportsTheResultAndWritesNothingBesideTheInput(t *testing.T) {
	ctx := t.Context()
	fixture := newStandaloneFixture(t)
	before, names := fileBytes(t, fixture.path), dirNames(t, filepath.Dir(fixture.path))
	report, err := DryRunClusterMigration(ctx, fixture.path, testBinding.Controller, clusterMigration())
	if err != nil {
		t.Fatal(err)
	}
	if report.Member != migrationOriginal.Name || report.AlreadyCluster || report.Instances != 1 || report.Volumes != 1 ||
		report.PendingIntents != 1 || report.AppliedRecords != 2 || report.RetiredIntents != 1 || report.Launches != 1 ||
		report.SnapshotInstances != 1 || report.SnapshotVolumes != 1 || report.DroppedPruneTargets != 1 || !report.PolicyMoved ||
		report.RefreshClaims != 1 || report.Bound != 1 || report.Images != 1 || report.DiskImports != 1 || len(report.Problems) != 0 {
		t.Fatalf("unexpected report: %+v", report)
	}
	if !bytes.Equal(fileBytes(t, fixture.path), before) || !slices.Equal(dirNames(t, filepath.Dir(fixture.path)), names) {
		t.Fatal("dry run wrote beside its input")
	}
	if _, err := DryRunClusterMigration(ctx, fixture.path, uuid.New(), clusterMigration()); !errors.Is(err, ErrWrongJournal) {
		t.Fatalf("dry run accepted another controller: %v", err)
	}
}

func TestDryRunClusterMigrationListsEveryProblem(t *testing.T) {
	ctx := t.Context()
	fixture := newStandaloneFixture(t,
		manifest.Identity{Kind: manifest.StorageVolumeKind, Project: "sandbox", Pool: "scratch", Name: "one"},
		manifest.Identity{Kind: manifest.StorageVolumeKind, Project: "sandbox", Pool: "scratch", Name: "two"})
	report, err := DryRunClusterMigration(ctx, fixture.path, testBinding.Controller, clusterMigration())
	if !errors.Is(err, ErrClusterMigration) || len(report.Problems) != 2 {
		t.Fatalf("problems not listed together: %+v, %v", report.Problems, err)
	}
}
