package engine

import "testing"

func TestPostconditionRestsOnTheSampledDiffNotTheObservationVersion(t *testing.T) {
	ready := actionStatus{Ready: true, Observed: 3}
	// The observer republished the unchanged resource after the action ran.
	if !postconditionVerified(true, ready, "Present", 7, "InSync") {
		t.Fatal("a republished, matching resource is not applied")
	}
	for name, verified := range map[string]bool{
		"stale source":   postconditionVerified(false, ready, "Present", 7, "InSync"),
		"failed action":  postconditionVerified(true, actionStatus{Observed: 7}, "Present", 7, "InSync"),
		"not observed":   postconditionVerified(true, ready, "Stale", 7, "InSync"),
		"no observation": postconditionVerified(true, ready, "Present", 0, "InSync"),
		"drift":          postconditionVerified(true, ready, "Present", 7, "Drifted"),
	} {
		if verified {
			t.Fatalf("%s counted as applied", name)
		}
	}
}
