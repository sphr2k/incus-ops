package engine

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
)

// pollLoop drives the trigger like sourceController.Run: a poll per wake.
func pollLoop(ctx context.Context, trigger *sourceTrigger, polls chan<- struct{}, result sourceSpec) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-trigger.wake:
		}
		trigger.begin()
		polls <- struct{}{}
		trigger.finish(result)
	}
}

func TestTriggerWakesTheSourcePollAndReportsItsOutcome(t *testing.T) {
	trigger := newSourceTrigger()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	polls := make(chan struct{}, 16)
	result := sourceSpec{Fresh: true, Candidate: strings.Repeat("b", 40)}
	result.Revision.Commit = strings.Repeat("b", 40)
	go pollLoop(ctx, trigger, polls, result)

	waitCtx, waitCancel := context.WithTimeout(ctx, 5*time.Second)
	defer waitCancel()
	got, err := trigger.Trigger(waitCtx, true)
	if err != nil || !got.Completed || !got.SourceFresh || got.ActiveRevision != result.Revision.Commit || got.RunID != 1 || got.Coalesced {
		t.Fatalf("trigger result %+v, %v", got, err)
	}
	if len(polls) != 1 {
		t.Fatalf("one trigger ran %d polls", len(polls))
	}
}

func TestTriggerBurstsCoalesceAndAreRateLimited(t *testing.T) {
	trigger := newSourceTrigger()
	first, coalesced := trigger.request()
	if first != 1 || coalesced {
		t.Fatalf("first trigger %d %t", first, coalesced)
	}
	// Triggers before the poll starts join it.
	for range 10 {
		if id, joined := trigger.request(); id != first || !joined {
			t.Fatalf("burst trigger got run %d joined=%t", id, joined)
		}
	}
	if len(trigger.wake) != 1 {
		t.Fatalf("burst queued %d wakes", len(trigger.wake))
	}
	<-trigger.wake
	trigger.begin()
	trigger.finish(sourceSpec{})
	// Within the rate limit a new run is assigned but its wake is delayed.
	second, _ := trigger.request()
	if second != 2 || len(trigger.wake) != 0 {
		t.Fatalf("rate limited trigger: run %d, wakes %d", second, len(trigger.wake))
	}
	select {
	case <-trigger.wake:
	case <-time.After(minTriggerInterval + 2*time.Second):
		t.Fatal("delayed wake never arrived")
	}
}

func TestTriggerWaitHonoursTheDeadline(t *testing.T) {
	trigger := newSourceTrigger()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := trigger.Trigger(ctx, true); err == nil {
		t.Fatal("wait without a poll returned success")
	}
}

func TestJournalRecordsCarryNoNativeDigestsOrMarkers(t *testing.T) {
	marker := journal.Marker{Controller: uuid.New(), Source: uuid.New(), Resource: uuid.New(), Desired: journal.Digest("sha256:" + strings.Repeat("c", 64))}
	secretish := journal.Digest("sha256:" + strings.Repeat("d", 64))
	entries := []journal.Entry{{
		Key:     manifest.Identity{Kind: manifest.InstanceKind, Project: "example", Name: "web"},
		Pending: &journal.Intent{ID: uuid.New(), Action: journal.Update, Phase: journal.Prepared, Marker: marker, Before: secretish, Postcondition: secretish, NativeUUID: "native-uuid"},
		Applied: &journal.Applied{ID: uuid.New(), Marker: marker, Postcondition: secretish, NativeUUID: "native-uuid", Retained: true},
		RetiredIntents: []journal.RetiredIntent{{IntentID: uuid.New(), Action: journal.Create, Marker: marker}},
	}}
	records := journalRecords(entries)
	if len(records) != 3 || records[0].State != "Pending" {
		t.Fatalf("records %+v", records)
	}
	data, err := json.Marshal(records)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{marker.Controller.String(), marker.Resource.String(), string(secretish), "native-uuid", "sha256:"} {
		if strings.Contains(string(data), forbidden) {
			t.Fatalf("journal projection leaks %q: %s", forbidden, data)
		}
	}
}
