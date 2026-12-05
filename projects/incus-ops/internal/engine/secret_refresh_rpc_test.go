package engine

import (
	"context"
	"errors"
	"net"
	"net/http"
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
	fixture.hub.Publish(session, publication.Revision,
		policy.Ack{Version: policy.Version, Revision: publication.Revision, Ready: []string{binding}, RefreshedAt: now},
		policy.RefreshReport{Revision: publication.Revision, Session: session, RefreshedAt: now,
			Results: map[string]policy.RefreshResult{binding: {State: policy.RefreshChanged, Startup: startup, Event: event, CheckedAt: now}}},
		nil, now)

	socket := filepath.Join(t.TempDir(), brokercontrol.SocketName)
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: brokercontrol.Handler(fixture), ReadHeaderTimeout: time.Second}
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	t.Cleanup(func() {
		_ = server.Close()
		if err := <-served; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("serve broker fixture: %v", err)
		}
	})
	client, err := brokercontrol.NewClient(socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)

	consume := func() (bool, error) {
		manager := secretRefreshControl{binding: binding, revision: publication.Revision, rpc: client, store: store, source: source}
		return manager.consume(ctx)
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
