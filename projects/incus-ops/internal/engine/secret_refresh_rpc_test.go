package engine

import (
	"context"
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
		hub: brokercontrol.NewStatusHub(session), calls: make(chan string, 3),
	}
	publish := func(result policy.RefreshResult) {
		fixture.hub.Publish(session, publication.Revision,
			policy.Ack{Version: policy.Version, Revision: publication.Revision, Ready: []string{binding}, RefreshedAt: now},
			policy.RefreshReport{Revision: publication.Revision, Session: session, RefreshedAt: now,
				Results: map[string]policy.RefreshResult{binding: result}}, nil, now)
	}
	client := startTestBrokerControl(t, testControlDir(t), fixture)

	control := func() secretRefreshControl {
		return secretRefreshControl{binding: binding, revision: publication.Revision, rpc: client, store: store, source: source}
	}
	consume := func() (bool, error) { return control().consume(ctx, policy.ActivationRestart) }
	for _, result := range []policy.RefreshResult{
		{State: policy.RefreshUnconfirmed},
		{State: policy.RefreshUnavailable, Startup: startup, CheckedAt: now},
		{State: policy.RefreshChanged, Startup: startup, Event: event, CheckedAt: now.Add(-policy.StartupWindow)},
	} {
		publish(result)
		if ok, err := consume(); ok || err != nil || len(fixture.calls) != 0 {
			t.Fatalf("unready refresh reached claim: %t, %v", ok, err)
		}
		if scope := control().changed(ctx); scope != "" {
			t.Fatalf("unready refresh reported a changed scope: %q", scope)
		}
	}
	publish(policy.RefreshResult{State: policy.RefreshChanged, Activation: policy.ActivationRestart, Startup: startup, Event: event, CheckedAt: now})
	if scope := control().changed(ctx); scope != policy.ActivationRestart || len(fixture.calls) != 0 {
		t.Fatalf("changed scope = %q, claims = %d; want Restart without a claim", scope, len(fixture.calls))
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

	// A Live change stays due after its claim until the broker has seen it
	// applied, so a materialization that failed after the claim is repeated
	// without another claim.
	live := uuid.New()
	publish(policy.RefreshResult{State: policy.RefreshChanged, Activation: policy.ActivationLive, Startup: startup, Event: live, CheckedAt: now})
	if scope := control().changed(ctx); scope != policy.ActivationLive {
		t.Fatalf("changed scope = %q, want Live", scope)
	}
	if ok, err := control().consume(ctx, policy.ActivationRestart); ok || err != nil || len(fixture.calls) != 0 {
		t.Fatalf("live-scoped change authorized a restart: %t, %v", ok, err)
	}
	fixture.reset()
	if ok, err := control().consume(ctx, policy.ActivationLive); ok || err == nil {
		t.Fatalf("lost response authorized materialization: %t, %v", ok, err)
	}
	<-fixture.calls
	if ok, err := control().consume(ctx, policy.ActivationLive); !ok || err != nil {
		t.Fatalf("live change was not claimed: %t, %v", ok, err)
	}
	<-fixture.calls
	reopen()
	if ok, err := control().consume(ctx, policy.ActivationLive); !ok || err != nil || len(fixture.calls) != 0 {
		t.Fatalf("unapplied live change is no longer due: %t, %v, claims %d", ok, err, len(fixture.calls))
	}
	publish(policy.RefreshResult{State: policy.RefreshUnchanged, Startup: startup, CheckedAt: now})
	if ok, err := control().consume(ctx, policy.ActivationLive); ok || err != nil {
		t.Fatalf("applied live change is still due: %t, %v", ok, err)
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
	f.calls <- req.Claim
	if f.claim == "" {
		f.claim = req.Claim
		return nil, connect.NewError(connect.CodeUnavailable, "synthetic lost receipt")
	}
	return &pb.ClaimReceipt{Claimed: req.Claim == f.claim}, nil
}
