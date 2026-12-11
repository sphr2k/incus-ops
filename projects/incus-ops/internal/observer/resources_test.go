package observer

import "testing"

func TestMemberScopedPointersAreDistinctAndStandalonePointersUnchanged(t *testing.T) {
	standalone := Key{Scope: Scope{Project: "lab", Kind: VolumeType, Pool: "local"}, Name: "data"}
	if got := standalone.Pointer().ID(); got != "lab/local/data" {
		t.Fatalf("standalone pointer changed: %s", got)
	}
	if got := standalone.CoveragePointer().ID(); got != "lab/"+VolumeType+"/local" {
		t.Fatalf("standalone coverage pointer changed: %s", got)
	}
	a, b := standalone, standalone
	a.Member, b.Member = "member-a", "member-b"
	if a.Pointer().ID() == b.Pointer().ID() || a.Pointer().ID() == standalone.Pointer().ID() {
		t.Fatal("same-named volumes on different members share an observation pointer")
	}
	if a.CoveragePointer().ID() == b.CoveragePointer().ID() || a.CoveragePointer().ID() == standalone.CoveragePointer().ID() {
		t.Fatal("member inventories share a coverage pointer")
	}
}
