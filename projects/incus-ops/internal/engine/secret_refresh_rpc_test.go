package engine

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/brokercontrol"
	pb "github.com/sphr2k/incus-ops/internal/brokercontrol/wire/v1"
	"github.com/sphr2k/incus-ops/internal/brokercontrol/wire/v1/controlpbconnect"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
	"github.com/sphr2k/incus-ops/internal/reconcile"
)

func TestRPCRefreshRecoversLostClaimResponseAcrossReconcilerRestart(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "journal")
	identity := journal.Binding{Controller: uuid.New(), Server: uuid.New(), Source: uuid.New()}
	store, err := journal.Initialize(ctx, path, identity)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if store != nil {
			_ = store.Close()
		}
	})
	reopen := func() {
		t.Helper()
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
		store, err = journal.Open(ctx, path, identity)
		if err != nil {
			t.Fatal(err)
		}
	}

	key := manifest.Identity{Kind: manifest.InstanceKind, Project: "example", Name: "workload"}
	source, err := store.ActivateSnapshotWithBindings(ctx, journal.Revision{}, strings.Repeat("a", 40), 1, []manifest.Identity{key})
	if err != nil {
		t.Fatal(err)
	}
	grant := ownedPolicyGrant(t, store, source, key)
	grant.RefreshInterval = time.Minute
	publication, err := store.PreparePolicy(ctx, source, uuid.New(), []policy.Binding{grant})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := policy.DecodeBundle(publication.Data)
	if err != nil {
		t.Fatal(err)
	}
	binding := snapshot.Bundle.Bindings[0].ID
	session, startup, event := uuid.New(), uuid.New(), uuid.New()
	now := time.Now()
	fixture := &refreshClaimFixture{
		hub: brokercontrol.NewStatusHub(session), calls: make(chan string, 8),
	}
	publishObserved := func(revision policy.Revision, session uuid.UUID, result policy.RefreshResult) {
		fixture.hub.Publish(session, revision,
			policy.Ack{Version: policy.Version, Revision: revision, Ready: []string{binding}, RefreshedAt: now},
			policy.RefreshReport{Revision: revision, Session: session, RefreshedAt: now,
				Results: map[string]policy.RefreshResult{binding: result}}, nil, now)
	}
	publish := func(result policy.RefreshResult) { publishObserved(publication.Revision, session, result) }
	client := startTestBrokerControl(t, testControlDir(t), fixture)

	manager := secretRefreshControl{binding: binding, revision: publication.Revision, rpc: client, source: source}
	control := func() *secretRefreshControl {
		manager.store = store
		return &manager
	}
	consume := func() (bool, error) { return control().consume(ctx, policy.ActivationRestart) }
	for _, result := range []policy.RefreshResult{
		{State: policy.RefreshUnconfirmed},
		{State: policy.RefreshUnavailable, Startup: startup, CheckedAt: now},
		{State: policy.RefreshChanged, Startup: startup, Event: event, CheckedAt: now.Add(-policy.RefreshFreshWindow)},
	} {
		publish(result)
		if ok, err := consume(); ok || err != nil || len(fixture.calls) != 0 {
			t.Fatalf("unready refresh reached claim: %t, %v", ok, err)
		}
		if scopes := control().changed(ctx); scopes != (reconcile.ChangedScopes{}) {
			t.Fatalf("unready refresh reported changed scopes: %+v", scopes)
		}
	}
	publish(policy.RefreshResult{State: policy.RefreshChanged, Restart: true, Startup: startup, Event: event, CheckedAt: now})
	if scopes := control().changed(ctx); scopes != (reconcile.ChangedScopes{Restart: true}) || len(fixture.calls) != 0 {
		t.Fatalf("changed scopes = %+v, claims = %d; want Restart without a claim", scopes, len(fixture.calls))
	}
	// A change of another scope is never claimed for this activation.
	if ok, err := control().consume(ctx, policy.ActivationLive); ok || err != nil || len(fixture.calls) != 0 {
		t.Fatalf("restart-scoped change was claimed as Live: %t, %v", ok, err)
	}
	if ok, err := consume(); ok || err == nil {
		t.Fatalf("lost response authorized restart: %t, %v", ok, err)
	}
	var first string
	select {
	case first = <-fixture.calls:
	default:
		t.Fatal("refresh never reached the broker")
	}
	reopen()
	if ok, err := consume(); !ok || err != nil {
		t.Fatalf("retry failed to recover the existing claim: %t, %v", ok, err)
	}
	if retry := <-fixture.calls; retry != first {
		t.Fatalf("retry allocated a new claim: %s vs %s", retry, first)
	}
	reopen()
	if ok, err := consume(); ok || err != nil {
		t.Fatalf("consumed claim authorized another restart: %t, %v", ok, err)
	}
	select {
	case <-fixture.calls:
		t.Fatal("consumed event was sent to the broker again")
	default:
	}

	// A Live change stays due after its claim until the broker has settled
	// it, so a materialization that failed after the claim is repeated
	// without another claim.
	live := uuid.New()
	publish(policy.RefreshResult{State: policy.RefreshChanged, Live: true, Startup: startup, Event: live, CheckedAt: now})
	if scopes := control().changed(ctx); scopes != (reconcile.ChangedScopes{Live: true}) {
		t.Fatalf("changed scopes = %+v, want Live", scopes)
	}
	if ok, err := control().consume(ctx, policy.ActivationRestart); ok || err != nil || len(fixture.calls) != 0 {
		t.Fatalf("live-scoped change authorized a restart: %t, %v", ok, err)
	}
	if err := control().liveApplied(ctx); err != nil || len(fixture.calls) != 0 {
		t.Fatalf("an unclaimed change was confirmed as applied: %v, calls %d", err, len(fixture.calls))
	}
	fixture.reset()
	if ok, err := control().consume(ctx, policy.ActivationLive); ok || err == nil {
		t.Fatalf("lost response authorized materialization: %t, %v", ok, err)
	}
	first = <-fixture.calls
	if ok, err := control().consume(ctx, policy.ActivationLive); !ok || err != nil {
		t.Fatalf("live change was not claimed: %t, %v", ok, err)
	}
	<-fixture.calls
	reopen()
	if ok, err := control().consume(ctx, policy.ActivationLive); !ok || err != nil || len(fixture.calls) != 0 {
		t.Fatalf("unapplied live change is no longer due: %t, %v, claims %d", ok, err, len(fixture.calls))
	}
	liveResult := policy.RefreshResult{State: policy.RefreshChanged, Live: true, Startup: startup, Event: live, CheckedAt: now}
	if err := control().liveCurrent(ctx); err != nil {
		t.Fatalf("current consumed claim was refused: %v", err)
	}
	checkRefused := func(reason string) {
		t.Helper()
		if err := control().liveCurrent(ctx); !errors.Is(err, errBinding) {
			t.Fatalf("superseded %s authorized exec: %v", reason, err)
		}
		if err := control().liveApplied(ctx); !errors.Is(err, errBinding) || len(fixture.calls) != 0 {
			t.Fatalf("superseded %s acknowledged application: %v", reason, err)
		}
	}
	newPolicy := publication.Revision
	newPolicy.Generation++
	publishObserved(newPolicy, session, liveResult)
	checkRefused("policy")
	publishObserved(publication.Revision, uuid.New(), liveResult)
	checkRefused("session")
	replaced := liveResult
	replaced.Startup = uuid.New()
	publish(replaced)
	checkRefused("startup")
	replaced = liveResult
	replaced.Event = uuid.New()
	publish(replaced)
	checkRefused("event")
	publish(liveResult)
	// The same claim confirms the application to the broker.
	if err := control().liveApplied(ctx); err != nil {
		t.Fatal(err)
	}
	if confirmed := <-fixture.calls; confirmed != first+" applied" {
		t.Fatalf("application was confirmed as %q, want claim %s", confirmed, first)
	}
	publish(policy.RefreshResult{State: policy.RefreshUnchanged, Startup: startup, CheckedAt: now})
	if ok, err := control().consume(ctx, policy.ActivationLive); ok || err != nil {
		t.Fatalf("applied live change is still due: %t, %v", ok, err)
	}

	// With both scopes changed and the restart not taken, Live is claimed on
	// its own; that claim never authorizes the restart.
	both := uuid.New()
	publish(policy.RefreshResult{State: policy.RefreshChanged, Restart: true, Live: true, Startup: startup, Event: both, CheckedAt: now})
	if scopes := control().changed(ctx); scopes != (reconcile.ChangedScopes{Restart: true, Live: true}) {
		t.Fatalf("changed scopes = %+v, want both", scopes)
	}
	fixture.reset()
	if _, err := control().consume(ctx, policy.ActivationLive); err == nil {
		t.Fatal("fixture did not lose the first claim response")
	}
	<-fixture.calls
	if ok, err := control().consume(ctx, policy.ActivationLive); !ok || err != nil {
		t.Fatalf("live part of a mixed change was not claimed: %t, %v", ok, err)
	}
	<-fixture.calls
	if ok, err := control().consume(ctx, policy.ActivationRestart); ok || err != nil || len(fixture.calls) != 0 {
		t.Fatalf("a live claim authorized a restart: %t, %v", ok, err)
	}

	// Generation counters cross the control RPC unchanged, and a report that
	// claims more applied than published is rejected as a whole.
	counted := policy.RefreshGenerations{RestartApplied: 3, RestartPublished: 4, LiveApplied: 5, LivePublished: 5}
	publish(policy.RefreshResult{State: policy.RefreshChanged, Restart: true, Startup: startup, Event: uuid.New(), CheckedAt: now, Generations: counted})
	if report, current := control().report(ctx); !current || report.Results[binding].Generations != counted {
		t.Fatalf("generations over the control RPC = %+v (current %t), want %+v", report.Results[binding].Generations, current, counted)
	}
	publish(policy.RefreshResult{State: policy.RefreshUnchanged, Startup: startup, CheckedAt: now,
		Generations: policy.RefreshGenerations{RestartApplied: 4, RestartPublished: 3}})
	if _, current := control().report(ctx); current {
		t.Fatal("a report with more applied than published was accepted")
	}

	// A broker that does not name scopes yet: a binding with any
	// Restart-scoped output needs a restart, a Live-only binding does not.
	publish(policy.RefreshResult{State: policy.RefreshChanged, Startup: startup, Event: uuid.New(), CheckedAt: now})
	if scopes := control().changed(ctx); scopes != (reconcile.ChangedScopes{Restart: true}) {
		t.Fatalf("unnamed change on a mixed binding = %+v, want Restart", scopes)
	}
	onlyLive := *control()
	onlyLive.liveOnly = true
	if scopes := onlyLive.changed(ctx); scopes != (reconcile.ChangedScopes{Live: true}) {
		t.Fatalf("unnamed change on a Live-only binding = %+v, want Live", scopes)
	}
}

func (f *refreshClaimFixture) reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.claim = ""
}

type refreshClaimFixture struct {
	controlpbconnect.UnimplementedBrokerControlHandler
	hub   *brokercontrol.StatusHub
	calls chan string
	mu    sync.Mutex
	claim string
}

func (f *refreshClaimFixture) GetStatus(ctx context.Context, req *pb.StatusRequest) (*pb.BrokerStatus, error) {
	return f.hub.GetStatus(ctx, req)
}

func (f *refreshClaimFixture) ClaimRefresh(_ context.Context, req *pb.ClaimRequest) (*pb.ClaimReceipt, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if req.Applied {
		f.calls <- req.Claim + " applied"
		return &pb.ClaimReceipt{Claimed: req.Claim == f.claim}, nil
	}
	f.calls <- req.Claim
	if f.claim == "" {
		f.claim = req.Claim
		return nil, connect.NewError(connect.CodeUnavailable, "synthetic lost receipt")
	}
	return &pb.ClaimReceipt{Claimed: req.Claim == f.claim}, nil
}
