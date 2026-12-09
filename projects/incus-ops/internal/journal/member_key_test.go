package journal

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

func TestLocalVolumeKeysUseEnrollmentIncarnation(t *testing.T) {
	key := manifest.Identity{Kind: manifest.StorageVolumeKind, Project: "lab", Pool: "local", Name: "data"}
	standalone, err := keyID(key)
	if err != nil || standalone != "StorageVolume/lab/local/data" {
		t.Fatalf("legacy key changed: %q, %v", standalone, err)
	}
	key.Member = "11111111-1111-4111-8111-111111111111"
	first, err := keyID(key)
	if err != nil {
		t.Fatal(err)
	}
	key.Member = "22222222-2222-4222-8222-222222222222"
	second, err := keyID(key)
	if err != nil || first == second || first == standalone || second == standalone {
		t.Fatalf("member-local keys collide: %q, %q, %v", first, second, err)
	}
	key.Member = "node-a"
	if _, err := keyID(key); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("mutable member name accepted: %v", err)
	}
	instance := testKey
	instance.Member = "11111111-1111-4111-8111-111111111111"
	if _, err := keyID(instance); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("instance identity became member-local: %v", err)
	}
}

func TestJournalRejectsVolumeKeysOutsideEnrollment(t *testing.T) {
	ctx := t.Context()
	member := uuid.New()
	j, err := InitializeCluster(ctx, filepath.Join(t.TempDir(), "cluster.db"), testBinding, []manifest.MemberEnrollment{{Name: "node-a", ID: member}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = j.Close() })
	standalone, _, _ := newJournal(t)
	key := manifest.Identity{Kind: manifest.StorageVolumeKind, Project: "lab", Pool: "local", Name: "data", Member: member.String()}
	if _, err := j.Get(ctx, key); err != nil {
		t.Fatal(err)
	}
	if _, err := standalone.Get(ctx, key); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("standalone member key: %v", err)
	}
	for _, selector := range []string{"", uuid.NewString()} {
		key.Member = selector
		if _, err := j.Get(ctx, key); !errors.Is(err, ErrUnsafe) {
			t.Fatalf("get outside enrollment: %v", err)
		}
		if err := j.editEntry(ctx, key, func(*Entry) error { t.Error("edited foreign entry"); return nil }); !errors.Is(err, ErrUnsafe) {
			t.Fatalf("edit outside enrollment: %v", err)
		}
	}
}

func TestClusterIntentRetainsMemberAfterReopen(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "cluster.db")
	members := []manifest.MemberEnrollment{{Name: "node-a", ID: uuid.New()}, {Name: "node-b", ID: uuid.New()}}
	j, err := InitializeCluster(ctx, path, testBinding, members)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = j.Close() })
	req := request(Revision{}, Create)
	if _, err := j.Prepare(ctx, req); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("missing member: %v", err)
	}
	req.Member = uuid.NewString()
	if _, err := j.Prepare(ctx, req); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("foreign member: %v", err)
	}
	set, err := manifest.DecodeCluster("sandbox", []string{"node-a"}, strings.NewReader(`{apiVersion: "incus-ops.io/v1alpha1", kind: Instance, metadata: {name: demo-app}, spec: {incus: {type: container}, placement: {member: node-a}}}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Revision, err = j.ActivateDesiredSnapshot(ctx, Revision{}, revisionOne, set, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Member = members[1].ID.String()
	if _, err := j.Prepare(ctx, req); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("registered but wrong member: %v", err)
	}
	req.Member = members[0].ID.String()
	intent, err := j.Prepare(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenCluster(ctx, path, testBinding, members)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	entry, err := reopened.Get(ctx, req.Key)
	if err != nil || entry.Pending == nil || entry.Pending.ID != intent.ID || entry.Pending.Member != req.Member {
		t.Fatalf("operation lost member on reopen: %+v, %v", entry.Pending, err)
	}
	// Simulate an inconsistent persisted intent that still names an enrolled member.
	if err := reopened.editEntry(ctx, req.Key, func(entry *Entry) error {
		entry.Pending.Member = members[1].ID.String()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := reopened.Submit(ctx, req.Key, intent.ID, noCall(t)); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("wrong-member dispatch: %v", err)
	}
	entry, err = reopened.Get(ctx, req.Key)
	if err != nil || entry.Pending == nil || entry.Pending.Phase != Prepared {
		t.Fatalf("refusal changed operation state: %v", err)
	}

}
