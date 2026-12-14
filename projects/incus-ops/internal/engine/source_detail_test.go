package engine

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/sphr2k/incus-ops/internal/gitsource"
)

const detailSentinel = "fixture-secret-sentinel"

var errSecretCause = errors.New("prior plan is incompatible\n-----BEGIN PRIVATE KEY-----\n" + detailSentinel +
	"\n-----END PRIVATE KEY----- token=" + detailSentinel)

func TestBlockedHandoffPublishesRedactedCauseAndWarnsOnce(t *testing.T) {
	ctx := t.Context()
	commit1, commit2 := strings.Repeat("1", 40), strings.Repeat("2", 40)
	baseSet, id1 := decodeManagementFixture(t, managementManifestYAML(strings.Repeat("a", 64), false))
	store, rev1 := openTestJournalWithActive(t, commit1, baseSet)
	coord := &fakeManagementCoordinator{scheduleErr: errSecretCause}
	sc := &sourceController{
		git: &fakeSnapshotSource{result: gitsource.Result{
			Snapshot:        gitsource.SnapshotFromFiles(commit2, "test", [][]byte{[]byte(managementManifestYAML(strings.Repeat("b", 64), false))}),
			FetchedRevision: commit2,
			Fresh:           true,
		}},
		store: store, project: "test", pools: []string{"local"}, managementIdentity: id1,
		handoff: &managementLifecycle{coordinator: coord, store: store, dir: t.TempDir(), identity: id1},
	}
	active, err := sc.restore(ctx)
	if err != nil {
		t.Fatal(err)
	}
	active.Fresh = true
	core, logs := observer.New(zapcore.DebugLevel)
	logger := zap.New(core)
	mod := &recordingModifier{st: state.WrapCore(inmem.NewState())}

	blocked := sc.poll(ctx, mod, logger, active, commit1)
	if blocked.Reason != "management_upgrade_blocked" || blocked.Revision != rev1 ||
		!strings.Contains(blocked.Detail, "prior plan is incompatible") || strings.Contains(blocked.Detail, detailSentinel) ||
		strings.Contains(blocked.Detail, "\n") {
		t.Fatalf("blocked schedule did not publish a redacted single-line cause: %+v", blocked)
	}
	// A digest upgrade is a supported handoff: its cause is not reported as
	// an identity change (#427).
	if strings.HasPrefix(blocked.Detail, "management identity changes") {
		t.Fatalf("a refused digest upgrade reads as an identity change: %q", blocked.Detail)
	}
	again := sc.poll(ctx, mod, logger, blocked, commit1)
	if again.Detail != blocked.Detail {
		t.Fatalf("persisting cause changed: %q -> %q", blocked.Detail, again.Detail)
	}
	warnings := logs.FilterLevelExact(zapcore.WarnLevel).FilterMessage("management handoff schedule blocked").All()
	repeats := logs.FilterLevelExact(zapcore.DebugLevel).FilterMessage("management handoff schedule blocked").All()
	if len(warnings) != 1 || len(repeats) != 1 || warnings[0].ContextMap()["detail"] != blocked.Detail ||
		warnings[0].ContextMap()["candidate"] != commit2 {
		t.Fatalf("expected one warning with cause and one debug repeat, got %+v / %+v", warnings, repeats)
	}

	coord.maintainErr = errors.New("resume handoff worker: password=" + detailSentinel)
	maintained := sc.poll(ctx, mod, logger, again, commit1)
	if maintained.Reason != "management_upgrade_blocked" || !strings.HasPrefix(maintained.Detail, "resume handoff worker") ||
		strings.Contains(maintained.Detail, detailSentinel) {
		t.Fatalf("blocked maintenance did not publish a redacted cause: %+v", maintained)
	}
	if got := logs.FilterLevelExact(zapcore.WarnLevel).FilterMessage("management handoff maintain blocked").Len(); got != 1 {
		t.Fatalf("expected one maintain warning, got %d", got)
	}
	coord.maintainErr, coord.maintainPending = nil, true
	if pending := sc.poll(ctx, mod, logger, maintained, commit1); pending.Reason != "management_upgrade_pending" || pending.Detail != "" {
		t.Fatalf("resolved block kept a stale cause: %+v", pending)
	}
	for _, entry := range logs.All() {
		for _, value := range entry.ContextMap() {
			if text, ok := value.(string); ok && strings.Contains(text, detailSentinel) {
				t.Fatalf("secret reached the log: %+v", entry)
			}
		}
	}
}

func TestSourceDetailReachesConsoleEventAndStatus(t *testing.T) {
	ctx := t.Context()
	st := state.WrapCore(inmem.NewState())
	spec := sourceSpec{Candidate: strings.Repeat("2", 40), Reason: "management_upgrade_blocked", Detail: "management identity changes from a to b"}
	if err := publishSource(ctx, &recordingModifier{st: st}, spec); err != nil {
		t.Fatal(err)
	}
	item, err := st.Get(ctx, metadata(sourceType, sourceID))
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := encodeStatus(json.NewEncoder(&out), state.Event{Type: state.Created, Resource: item}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `"Detail":"management identity changes from a to b"`) {
		t.Fatalf("console event omits the cause: %s", out.String())
	}
	baseSet, _ := decodeManagementFixture(t, managementManifestYAML(strings.Repeat("a", 64), false))
	store, _ := openTestJournalWithActive(t, strings.Repeat("1", 40), baseSet)
	publisher := &statusPublisher{runtime: &Runtime{st: st, store: store, source: &sourceController{}}}
	report := publisher.sample(ctx)
	if report.Source.Reason != "management_upgrade_blocked" || report.Source.Detail != spec.Detail {
		t.Fatalf("status omits the cause: %+v", report.Source)
	}

	spec.Reason, spec.Detail = "source_unverified", ""
	if err := publishSource(ctx, &recordingModifier{st: st}, spec); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	item, _ = st.Get(ctx, metadata(sourceType, sourceID))
	if err := encodeStatus(json.NewEncoder(&out), state.Event{Type: state.Updated, Resource: item}); err != nil || strings.Contains(out.String(), "Detail") {
		t.Fatalf("event without cause still carries a detail: %s %v", out.String(), err)
	}
}

func TestRejectedGitSourcePublishesRedactedCause(t *testing.T) {
	ctx := t.Context()
	commit := strings.Repeat("1", 40)
	candidate := strings.Repeat("2", 40)
	baseSet, _ := decodeManagementFixture(t, managementManifestYAML(strings.Repeat("a", 64), false))
	store, rev := openTestJournalWithActive(t, commit, baseSet)
	sc := &sourceController{
		git: &fakeSnapshotSource{
			result: gitsource.Result{FetchedRevision: candidate, Fresh: false},
			err:    errSecretCause,
		},
		store: store, project: "test", pools: []string{"local"},
	}
	active, err := sc.restore(ctx)
	if err != nil {
		t.Fatal(err)
	}
	active.Fresh = true
	core, logs := observer.New(zapcore.DebugLevel)
	logger := zap.New(core)

	rejected := sc.poll(ctx, &recordingModifier{st: state.WrapCore(inmem.NewState())}, logger, active, commit)
	if rejected.Reason != "source_unverified" || rejected.Revision != rev || rejected.Candidate != candidate ||
		!strings.Contains(rejected.Detail, "prior plan is incompatible") || strings.Contains(rejected.Detail, detailSentinel) ||
		strings.Contains(rejected.Detail, "\n") {
		t.Fatalf("rejected source hides its cause: %+v", rejected)
	}
	warnings := logs.FilterLevelExact(zapcore.WarnLevel).FilterMessage("git source rejected").All()
	if len(warnings) != 1 || warnings[0].ContextMap()["detail"] != rejected.Detail {
		t.Fatalf("rejected source is not logged once: %v", warnings)
	}
}
