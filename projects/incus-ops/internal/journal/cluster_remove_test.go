package journal

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
)

const (
	removalInstance = `{apiVersion: "incus-ops.io/v1alpha1", kind: Instance, metadata: {name: demo-app}, spec: {incus: {type: container}, placement: {member: %s}}}`
	removalVolume   = `{apiVersion: "incus-ops.io/v1alpha1", kind: StorageVolume, metadata: {name: data}, spec: {pool: local, placement: {member: %s}}}`
)

// removalBinding is a grant ID of the removed member's broker policy.
var removalBinding = "b-" + strings.Repeat("a", 32)

func removalSet(t *testing.T, member string, members ...string) manifest.Set {
	t.Helper()
	set, err := manifest.DecodeCluster("sandbox", members,
		strings.NewReader(fmt.Sprintf(removalVolume, member)), strings.NewReader(fmt.Sprintf(removalInstance, member)))
	if err != nil {
		t.Fatal(err)
	}
	return set
}

// removalJournal opens a cluster journal of node-a and node-b whose active
// revision places the instance and the volume on member.
func removalJournal(t *testing.T, member string) (*Journal, string, Revision) {
	t.Helper()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "journal")
	j, err := InitializeCluster(ctx, path, testBinding, []manifest.MemberEnrollment{migrationOriginal, migrationAdded})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = j.Close() })
	rev, err := j.ActivateDesiredSnapshot(ctx, Revision{}, revisionOne, removalSet(t, member, "node-a", "node-b"), nil)
	if err != nil {
		t.Fatal(err)
	}
	return j, path, rev
}

// removalMarker is a marker of this journal's controller and source.
func removalMarker() Marker {
	return Marker{Controller: testBinding.Controller, Source: testBinding.Source, Resource: uuid.New(), Desired: Hash([]byte("desired"))}
}

func TestCheckAndRemoveMemberAcceptAnEmptyMemberAndReopenShorter(t *testing.T) {
	ctx := t.Context()
	j, path, rev := removalJournal(t, migrationOriginal.Name)
	pin := BrokerPin{Incarnation: uuid.New(), Certificate: Hash([]byte("broker certificate"))}
	if err := j.RecordBrokerPin(ctx, migrationAdded.ID, pin); err != nil {
		t.Fatal(err)
	}
	next := removalSet(t, migrationOriginal.Name, migrationOriginal.Name)
	if err := j.CheckRemoveMember(ctx, rev, []string{migrationAdded.Name}, next); err != nil {
		t.Fatalf("an empty member is refused: %v", err)
	}
	if err := j.CheckRemoveMember(ctx, Revision{}, []string{migrationAdded.Name}, next); !errors.Is(err, ErrStale) {
		t.Fatalf("a stale revision passed the check: %v", err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	removed, err := RemoveMember(ctx, path, testBinding, []manifest.MemberEnrollment{migrationOriginal}, next)
	if err != nil || len(removed) != 1 || removed[0] != migrationAdded.Name {
		t.Fatalf("removal = %v, %v", removed, err)
	}
	if _, err := os.Stat(path + memberRemovalBackup + migrationAdded.Name); err != nil {
		t.Fatalf("the journal before the removal was not kept: %v", err)
	}

	reopened, err := OpenCluster(ctx, path, testBinding, []manifest.MemberEnrollment{migrationOriginal})
	if err != nil {
		t.Fatalf("the shorter enrollment does not open: %v", err)
	}
	if len(reopened.enrollment) != 1 || reopened.enrollment[migrationOriginal.Name] != migrationOriginal.ID {
		t.Fatalf("enrollment after removal: %v", reopened.enrollment)
	}
	pins, err := reopened.BrokerPins(ctx)
	if err != nil || len(pins) != 0 {
		t.Fatalf("broker pin of the removed member kept: %v, %v", pins, err)
	}
	if _, err := reopened.MemberPolicy(ctx, migrationAdded.ID); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("policy of the removed member still addressable: %v", err)
	}
	if active, err := reopened.Active(ctx); err != nil || active != rev {
		t.Fatalf("revision fence changed: %+v, %v", active, err)
	}
	// Each open takes the file lock, so the reopened handle closes first.
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}
	shorter, migrated, err := OpenOrMigrateCluster(ctx, path, testBinding, ClusterMigration{Members: []manifest.MemberEnrollment{migrationOriginal}, Original: migrationOriginal.Name, Pools: []string{"local"}})
	if err != nil || migrated {
		t.Fatalf("the shorter journal is not a plain reopen: %v, %v", migrated, err)
	}
	if err := shorter.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenCluster(ctx, path, testBinding, []manifest.MemberEnrollment{migrationOriginal, migrationAdded}); !errors.Is(err, ErrWrongJournal) {
		t.Fatalf("a re-added member opened the shorter journal: %v", err)
	}
	if _, err := OpenCluster(ctx, path, testBinding, []manifest.MemberEnrollment{migrationOriginal, {Name: "node-c", ID: uuid.New()}}); !errors.Is(err, ErrWrongJournal) {
		t.Fatalf("an added member opened the shorter journal: %v", err)
	}
	// An added member is no removal: the journal stays unchanged and the
	// enrollment mismatch is named as before.
	before := fileBytes(t, path)
	added := []manifest.MemberEnrollment{migrationOriginal, {Name: "node-c", ID: uuid.New()}}
	if removed, err := RemoveMember(ctx, path, testBinding, added, next); err != nil || removed != nil {
		t.Fatalf("an added member was applied as a removal: %v, %v", removed, err)
	}
	if _, _, err := OpenOrMigrateCluster(ctx, path, testBinding, ClusterMigration{Members: added, Original: migrationOriginal.Name, Pools: []string{"local"}}); !errors.Is(err, ErrEnrollmentChanged) {
		t.Fatalf("an added member was not refused: %v", err)
	}
	if !bytes.Equal(before, fileBytes(t, path)) {
		t.Fatal("a refused enrollment changed the journal")
	}
}

func TestRemoveMemberRefusesEachRecordKindAndLeavesTheJournalUnchanged(t *testing.T) {
	grantBinding := func(t *testing.T, j *Journal, rev Revision) policy.Revision {
		data, policyRev, err := (policy.Bundle{Version: policy.Version, Epoch: uuid.New(), Generation: 1, Bindings: []policy.Binding{{
			ID: removalBinding, ResourceID: uuid.New(), Project: "sandbox", Instance: "demo-app", Provider: policy.Doppler,
			Env: map[string]string{"VALUE": "FIXTURE"}, RefreshInterval: time.Minute}}}).Encode()
		if err != nil {
			t.Fatal(err)
		}
		if err := j.modify(t.Context(), newDocument(headerID, document{}), func(d *document) error {
			d.Header.MemberPolicies = map[uuid.UUID]PolicyPublication{migrationAdded.ID: {Source: rev, Revision: policyRev, Data: data}}
			// A grant of an instance is valid only while that instance is bound.
			d.Header.Bound = []manifest.Identity{testKey}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return policyRev
	}
	cases := []struct {
		name   string
		member string
		setup  func(t *testing.T, j *Journal, rev Revision)
		next   func(t *testing.T) manifest.Set
		want   string
	}{
		{name: "instance applied on the member", member: migrationOriginal.Name, setup: func(t *testing.T, j *Journal, rev Revision) {
			if err := j.editEntry(t.Context(), testKey, func(e *Entry) error {
				e.Applied = &Applied{Member: migrationAdded.ID.String(), Revision: rev, Marker: removalMarker(), Postcondition: Hash([]byte("post")), Lifecycle: Persistent}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}, want: "instances [demo-app]"},
		{name: "volume declared on the member", member: migrationOriginal.Name, setup: func(t *testing.T, j *Journal, rev Revision) {
			key := manifest.Identity{Kind: manifest.StorageVolumeKind, Project: "sandbox", Pool: "local", Name: "scratch", Member: migrationAdded.ID.String()}
			if err := j.editEntry(t.Context(), key, func(e *Entry) error {
				e.Applied = &Applied{Revision: rev, Marker: removalMarker(), Postcondition: Hash([]byte("post")), Lifecycle: Persistent}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}, want: "volumes [scratch]"},
		{name: "launch of an instance applied on the member", member: migrationOriginal.Name, setup: func(t *testing.T, j *Journal, rev Revision) {
			if err := j.editEntry(t.Context(), testKey, func(e *Entry) error {
				marker := removalMarker()
				e.Applied = &Applied{Member: migrationAdded.ID.String(), Revision: rev, Marker: marker, Postcondition: Hash([]byte("post")), Lifecycle: Persistent}
				e.Launch = &Launch{ResourceID: marker.Resource, BindingID: removalBinding, Generation: 1, Contract: Hash([]byte("contract")), Origin: Hash([]byte("origin"))}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}, want: "instances [demo-app], launches [demo-app]"},
		{name: "bound grant of the member", member: migrationOriginal.Name, setup: func(t *testing.T, j *Journal, rev Revision) {
			grantBinding(t, j, rev)
		}, want: "bound [demo-app]"},
		{name: "refresh claim of a grant of the member", member: migrationOriginal.Name, setup: func(t *testing.T, j *Journal, rev Revision) {
			policyRev := grantBinding(t, j, rev)
			if err := j.modify(t.Context(), newDocument(headerID, document{}), func(d *document) error {
				claim := RefreshClaim{Revision: policyRev, Session: uuid.New(), Startup: uuid.New(), Event: uuid.New(), ID: uuid.New()}
				d.Header.RefreshClaims = map[string]RefreshClaim{removalBinding: claim}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}, want: "bound [demo-app], refresh claims [demo-app]"},
		{name: "active snapshot places an instance on the member", member: migrationAdded.Name, want: "instances [demo-app]"},
		{name: "candidate places an instance on the member", member: migrationOriginal.Name, next: func(t *testing.T) manifest.Set {
			return removalSet(t, migrationAdded.Name, migrationOriginal.Name, migrationAdded.Name)
		}, want: "instances [demo-app]"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			j, path, rev := removalJournal(t, tc.member)
			if tc.setup != nil {
				tc.setup(t, j, rev)
			}
			next := removalSet(t, migrationOriginal.Name, migrationOriginal.Name)
			if tc.next != nil {
				next = tc.next(t)
			}
			want := "cluster member " + migrationAdded.Name + " still holds records: " + tc.want
			if err := j.CheckRemoveMember(ctx, rev, []string{migrationAdded.Name}, next); !errors.Is(err, ErrUnsafe) || !strings.Contains(err.Error(), want) {
				t.Fatalf("check = %v, want %q", err, want)
			}
			if err := j.Close(); err != nil {
				t.Fatal(err)
			}
			before := fileBytes(t, path)
			if _, err := RemoveMember(ctx, path, testBinding, []manifest.MemberEnrollment{migrationOriginal}, next); !errors.Is(err, ErrUnsafe) || !strings.Contains(err.Error(), want) {
				t.Fatalf("removal = %v, want %q", err, want)
			}
			if !bytes.Equal(before, fileBytes(t, path)) {
				t.Fatal("a refused removal changed the journal")
			}
		})
	}
}

func TestRemoveMemberRefusesTheStandaloneMember(t *testing.T) {
	ctx := t.Context()
	fixture := newStandaloneFixture(t)
	j, _, err := OpenOrMigrateCluster(ctx, fixture.path, testBinding, clusterMigration())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = j.Close() })
	active, err := j.Active(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := j.CheckRemoveMember(ctx, active, []string{migrationOriginal.Name}, manifest.Set{}); !errors.Is(err, ErrUnsafe) || !strings.Contains(err.Error(), "standalone member node-a cannot be removed") {
		t.Fatalf("the standalone member can be removed: %v", err)
	}
}
