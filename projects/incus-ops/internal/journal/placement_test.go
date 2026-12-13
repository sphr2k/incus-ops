package journal

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/sphr2k/incus-ops/internal/manifest"
)

func TestCheckClusterPlacementFromDurableSnapshot(t *testing.T) {
	members := []string{"node-a", "node-b"}
	decode := func(member string) manifest.Set {
		t.Helper()
		set, err := manifest.DecodeCluster("lab", members, strings.NewReader(`{apiVersion: "incus-ops.io/v1alpha1", kind: Instance, metadata: {name: app}, spec: {incus: {type: container}, placement: {member: `+member+`}}}`))
		if err != nil {
			t.Fatal(err)
		}
		return set
	}
	before, moved := decode("node-a"), decode("node-b")
	data, err := manifest.EncodeClusterSnapshot(before, members)
	if err != nil {
		t.Fatal(err)
	}
	j, _, rev := newJournal(t)
	if err := j.CheckClusterPlacement(t.Context(), rev, before, members); !errors.Is(err, ErrWrongJournal) {
		t.Fatalf("missing predecessor: %v", err)
	}
	if err := j.modify(t.Context(), newDocument(headerID, document{}), func(d *document) error { d.Header.Snapshot = data; d.Header.SnapshotSize = 1; return nil }); err != nil {
		t.Fatal(err)
	}
	if err := j.CheckClusterPlacement(t.Context(), rev, before, members); err != nil {
		t.Fatal(err)
	}
	if err := j.CheckClusterPlacement(t.Context(), rev, moved, members); err == nil {
		t.Fatal("implicit move accepted")
	}
	if err := j.CheckClusterPlacement(t.Context(), Revision{}, before, members); !errors.Is(err, ErrStale) {
		t.Fatalf("stale predecessor: %v", err)
	}
}

func TestRemovedBindingRevocationRequiresRecordedMemberAndIncarnation(t *testing.T) {
	names := []string{"node-a", "node-b"}
	placement := map[string]uuid.UUID{names[0]: uuid.New(), names[1]: uuid.New()}
	j := &Journal{enrollment: placement}
	set, err := manifest.DecodeCluster("lab", names, strings.NewReader(
		`{apiVersion: "incus-ops.io/v1alpha1", kind: Instance, metadata: {name: remaining}, spec: {incus: {type: container}, placement: {member: node-a}}}`))
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := manifest.EncodeClusterSnapshot(set, names)
	if err != nil {
		t.Fatal(err)
	}
	h := &header{Snapshot: snapshot}
	incarnation := uuid.NewString()
	entry := &Entry{Applied: &Applied{Member: placement["node-b"].String(), NativeUUID: incarnation}, Launch: &Launch{}}
	req := Request{
		Key:    manifest.Identity{Kind: manifest.InstanceKind, Project: "lab", Name: "removed"},
		Member: entry.Applied.Member, Live: Live{NativeUUID: incarnation}, RevokeBinding: true,
	}
	if err := j.checkOperationPlacement(h, req, entry); err != nil {
		t.Fatalf("recorded member and incarnation: %v", err)
	}
	for name, modify := range map[string]func(*Request){
		"ordinary update":            func(r *Request) { r.RevokeBinding = false },
		"unrelated enrolled member":  func(r *Request) { r.Member = placement["node-a"].String() },
		"replacement incarnation":    func(r *Request) { r.Live.NativeUUID = uuid.NewString() },
		"declared on another member": func(r *Request) { r.Key.Name = "remaining" },
	} {
		t.Run(name, func(t *testing.T) {
			request := req
			modify(&request)
			if err := j.checkOperationPlacement(h, request, entry); !errors.Is(err, ErrUnsafe) {
				t.Fatalf("placement check: %v", err)
			}
		})
	}
}

func TestClusterActivationRejectsVolumeRelocationOnEveryPath(t *testing.T) {
	ctx := t.Context()
	names := []string{"node-a", "node-b"}
	members := []manifest.MemberEnrollment{{Name: "node-a", ID: uuid.New()}, {Name: "node-b", ID: uuid.New()}}
	decode := func(placements ...string) manifest.Set {
		t.Helper()
		var docs []string
		for _, member := range placements {
			docs = append(docs, `{apiVersion: "incus-ops.io/v1alpha1", kind: StorageVolume, metadata: {name: data}, spec: {pool: local, placement: {member: `+member+`}}}`)
		}
		set, err := manifest.DecodeCluster("lab", names, strings.NewReader(strings.Join(docs, "\n---\n")))
		if err != nil {
			t.Fatal(err)
		}
		return set
	}
	j, err := InitializeCluster(ctx, filepath.Join(t.TempDir(), "journal.db"), testBinding, members)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = j.Close() })
	revision, err := j.ActivateDesiredSnapshot(ctx, Revision{}, revisionOne, decode("node-a"), nil)
	if err != nil {
		t.Fatal(err)
	}
	moved := decode("node-b")
	if err := j.CheckDesiredSnapshot(ctx, revision, revisionTwo, moved, nil); !errors.Is(err, ErrPlacementTransition) {
		t.Fatalf("check accepted a volume relocation: %v", err)
	}
	if _, err := j.ActivateDesiredSnapshot(ctx, revision, revisionTwo, moved, nil); !errors.Is(err, ErrPlacementTransition) {
		t.Fatalf("activation accepted a volume relocation: %v", err)
	}
	if _, err := j.ActivateDesiredSnapshot(ctx, revision, revisionTwo, decode("node-a", "node-b"), nil); err != nil {
		t.Fatalf("independent same-named volume rejected: %v", err)
	}
}

func TestClusterActivationAfterReopen(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "journal.db")
	members := []manifest.MemberEnrollment{{Name: "node-a", ID: uuid.New()}, {Name: "node-b", ID: uuid.New()}}
	decode := func(member string) manifest.Set {
		t.Helper()
		set, err := manifest.DecodeCluster("lab", []string{"node-a", "node-b"}, strings.NewReader(`{apiVersion: "incus-ops.io/v1alpha1", kind: Instance, metadata: {name: app}, spec: {incus: {type: container}, placement: {member: `+member+`}}}`))
		if err != nil {
			t.Fatal(err)
		}
		return set
	}
	j, err := InitializeCluster(ctx, path, testBinding, members)
	if err != nil {
		t.Fatal(err)
	}
	original := decode("node-a")
	revision, err := j.ActivateDesiredSnapshot(ctx, Revision{}, revisionOne, original, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, path, testBinding); !errors.Is(err, ErrWrongJournal) {
		t.Fatalf("standalone open: %v", err)
	}
	replacement := append([]manifest.MemberEnrollment(nil), members...)
	replacement[0].ID = uuid.New()
	if _, err := OpenCluster(ctx, path, testBinding, replacement); !errors.Is(err, ErrWrongJournal) {
		t.Fatalf("replacement open: %v", err)
	}
	j, err = OpenCluster(ctx, path, testBinding, members)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = j.Close() })
	if _, err := j.ActivateDesiredSnapshot(ctx, revision, revisionTwo, decode("node-b"), nil); err == nil {
		t.Fatal("implicit move accepted after reopen")
	}
	if got, _, err := j.ActiveSnapshot(ctx); err != nil || got != revision {
		t.Fatalf("rejected activation changed revision: %v, %v", got, err)
	}
	if _, err := j.ActivateDesiredSnapshot(ctx, revision, revisionTwo, original, nil); err != nil {
		t.Fatal(err)
	}
}
