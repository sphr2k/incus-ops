package engine

import (
	"errors"
	"testing"

	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/reconcile"
)

func TestALostRaceKeepsTheAppliedStatusOfItsRevision(t *testing.T) {
	rev := journal.Revision{Commit: "a", Generation: 2}
	applied := actionStatus{Revision: rev, Ready: true}
	failed := actionStatus{Revision: rev, Reason: "authority_unavailable"}
	for _, err := range []error{reconcile.ErrGuard, journal.ErrStale} {
		if !keepAppliedStatus(applied, failed, err) {
			t.Fatalf("%v replaced the applied status", err)
		}
	}
	if keepAppliedStatus(applied, failed, errors.New("native write failed")) {
		t.Fatal("a real failure kept the applied status")
	}
	if keepAppliedStatus(actionStatus{Revision: rev}, failed, reconcile.ErrGuard) {
		t.Fatal("a pending status was kept as applied")
	}
	next := actionStatus{Revision: journal.Revision{Commit: "b", Generation: 3}, Reason: "authority_unavailable"}
	if keepAppliedStatus(applied, next, reconcile.ErrGuard) {
		t.Fatal("an applied status of another revision was kept")
	}
}
