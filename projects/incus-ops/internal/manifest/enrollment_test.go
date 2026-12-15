package manifest

import (
	"testing"

	"github.com/google/uuid"
)

func TestEnrollmentResolvesDurableVolumeKeys(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	members := []MemberEnrollment{{Name: "node-a", ID: a}, {Name: "node-b", ID: b}}
	index, err := NewEnrollmentIndex(members)
	if err != nil {
		t.Fatal(err)
	}
	key := Identity{Kind: StorageVolumeKind, Project: "lab", Name: "data", Pool: "local", Member: "node-a"}
	members[0].ID = b
	got, err := index.LocalVolumeKey(key)
	if err != nil || got.Member != a.String() || key.Member != "node-a" {
		t.Fatalf("unexpected durable key: %+v, %v", got, err)
	}
	replacement, err := NewEnrollmentIndex([]MemberEnrollment{{Name: "node-a", ID: b}})
	if err != nil {
		t.Fatal(err)
	}
	next, err := replacement.LocalVolumeKey(key)
	if err != nil || next == got || next.Member != b.String() {
		t.Fatalf("replacement inherited old key: %+v, %v", next, err)
	}
	for _, member := range []string{"", a.String(), "missing"} {
		key.Member = member
		if _, err := index.LocalVolumeKey(key); err == nil {
			t.Fatalf("accepted unregistered selector %q", member)
		}
	}
	if _, err := NewEnrollmentIndex(members); err == nil {
		t.Fatal("accepted duplicate ID")
	}
	if _, err := NewEnrollmentIndex([]MemberEnrollment{{Name: "node-a", ID: a}, {Name: "node-a", ID: b}}); err == nil {
		t.Fatal("accepted duplicate name")
	}
}
