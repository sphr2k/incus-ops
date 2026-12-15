package engine

import (
	"testing"
	"time"

	"github.com/sphr2k/incus-ops/internal/observer"
)

func TestAVerifiedSourceOutlastsTheSampleThatPublishesIt(t *testing.T) {
	verified := time.Now()
	// homelab: verified 22 s before publication by a 16 s sample, read 10 s
	// later; the source verifies every 15 s.
	if until := sourceValidUntil(verified, 15*time.Second); !until.After(verified.Add(22*time.Second + 10*time.Second)) {
		t.Fatalf("a verified source expired at %s", until.Sub(verified))
	}
}

func TestAResyncKeepsTheLastCompleteObservation(t *testing.T) {
	now := time.Now()
	resyncing := observer.CoverageSpec{Connected: true, Reason: "resyncing", LastSuccess: now.Add(-time.Minute)}
	if !readbackCovered(resyncing, now) {
		t.Fatal("a periodic resync withdrew the readback")
	}
	for name, c := range map[string]observer.CoverageSpec{
		"disconnected":         {Reason: "resyncing", LastSuccess: now.Add(-time.Minute)},
		"never complete":       {Connected: true, Reason: "resyncing"},
		"stale":                {Connected: true, Complete: true, LastSuccess: now.Add(-11 * time.Minute)},
		"held member":          {Connected: true, Reason: "unknown_location", LastSuccess: now.Add(-time.Minute)},
		"incomplete inherited": {Connected: true, Reason: "inherited_scope", LastSuccess: now.Add(-time.Minute)},
	} {
		if readbackCovered(c, now) {
			t.Fatalf("%s coverage counted for readback", name)
		}
	}
}
