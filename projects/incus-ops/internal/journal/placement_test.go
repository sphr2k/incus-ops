package journal

import (
	"errors"
	"strings"
	"testing"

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
