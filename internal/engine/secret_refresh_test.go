package engine

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/policy"
)

func TestRefreshControlConsumesFreshChangeOnlyOnce(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	manager := secretRefreshControl{
		ack: root, control: root, binding: "b-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		revision: policy.Revision{Epoch: uuid.New(), Generation: 1, Hash: strings.Repeat("a", 64)},
	}
	ctx := t.Context()
	session := uuid.New()
	writeReport := func(result policy.RefreshResult) {
		t.Helper()
		report := policy.RefreshReport{Revision: manager.revision, Session: session, RefreshedAt: time.Now(),
			Results: map[string]policy.RefreshResult{manager.binding: result}}
		raw, err := json.Marshal(report)
		if err != nil || policy.WriteFile(root, policy.RefreshFile, raw, 0o644) != nil {
			t.Fatal("could not write refresh report")
		}
	}
	consume := func(want bool) {
		t.Helper()
		if got, err := manager.consume(ctx); err != nil || got != want {
			t.Fatalf("want consumption %t, got %t: %v", want, got, err)
		}
	}
	writeReport(policy.RefreshResult{State: policy.RefreshUnconfirmed})
	consume(false)
	if err := manager.prepare(ctx); err != nil {
		t.Fatal(err)
	}
	first, err := policy.ReadStartup(root, manager.binding)
	if err != nil || first.Session != session {
		t.Fatal("did not arm startup for the current broker session")
	}
	writeReport(policy.RefreshResult{State: policy.RefreshUnavailable, Startup: first.ID, CheckedAt: time.Now()})
	consume(false)
	event := uuid.New()
	writeReport(policy.RefreshResult{State: policy.RefreshChanged, Startup: first.ID, Event: event, CheckedAt: time.Now().Add(-policy.StartupWindow)})
	consume(false)
	writeReport(policy.RefreshResult{State: policy.RefreshChanged, Startup: uuid.New(), Event: event, CheckedAt: time.Now()})
	consume(false)
	writeReport(policy.RefreshResult{State: policy.RefreshChanged, Startup: first.ID, Event: event, CheckedAt: time.Now()})
	consume(true)
	consume(false)
	if err := manager.prepare(ctx); err != nil {
		t.Fatal(err)
	}
	second, err := policy.ReadStartup(root, manager.binding)
	if err != nil || second.ID == first.ID || second.Consumed != event {
		t.Fatal("the next authorized start lost its consumed refresh event")
	}
	consume(false)
}
