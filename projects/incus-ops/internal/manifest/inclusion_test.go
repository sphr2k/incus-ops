package manifest

import (
	"fmt"
	"strings"
	"testing"
)

func TestIncludeIndependentDeclarationsAndPreserveDeletionEvidence(t *testing.T) {
	const project = "fixture"
	volume := func(name, spec string) string {
		return fmt.Sprintf("apiVersion: incus-ops.io/v1alpha1\nkind: StorageVolume\nmetadata: {name: %s}\nspec: %s\n", name, spec)
	}
	var docs []string
	for i := range 9 {
		docs = append(docs, volume(fmt.Sprintf("valid-%d", i), "{pool: local}"))
	}
	docs = append(docs[:3], append([]string{volume("broken", "{pool: 123}")}, docs[3:]...)...)
	decode := func() Set {
		t.Helper()
		set, err := DecodeIncludedFiles(t.Context(), project, nil, [][]byte{[]byte(strings.Join(docs, "---\n"))}, Inclusion{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return set
	}
	broken := Identity{Kind: StorageVolumeKind, Project: project, Pool: "local", Name: "broken"}
	known := decode()
	if len(known.StorageVolumes) != 9 || known.Inclusion.Unknown || !known.Inclusion.Protects(broken) {
		t.Fatalf("identifiable invalid doc: %+v", known.Inclusion)
	}

	docs[3] = "malformed: [\n"
	unknown := decode()
	if len(unknown.StorageVolumes) != 9 || !unknown.Inclusion.Unknown {
		t.Fatalf("unreadable document lost independent declarations: count=%d, evidence=%+v", len(unknown.StorageVolumes), unknown.Inclusion)
	}

	docs[3] = docs[0]
	duplicate := decode()
	key := Identity{Kind: StorageVolumeKind, Project: project, Pool: "local", Name: "valid-0"}
	if len(duplicate.StorageVolumes) != 8 || duplicate.Inclusion.Unknown || !duplicate.Inclusion.Protects(key) {
		t.Fatalf("duplicate must exclude both documents: %+v", duplicate.Inclusion)
	}
	data, err := EncodeSnapshot(duplicate)
	if err != nil {
		t.Fatal(err)
	}
	roundTrip, err := DecodeSnapshot(data)
	if err != nil || !roundTrip.Inclusion.Protects(key) {
		t.Fatalf("snapshot round trip lost exclusion evidence: %v", err)
	}
}
