//go:build linux || darwin

package engine

import (
	"bytes"
	"context"
	"encoding/pem"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cosi-project/runtime/pkg/resource/typed"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/broker"
	"github.com/sphr2k/incus-ops/internal/brokercontrol"
	"github.com/sphr2k/incus-ops/internal/brokercontrol/brokertest"
	"github.com/sphr2k/incus-ops/internal/gitsource"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
	"github.com/sphr2k/incus-ops/internal/reconcile"
)

func TestOfflineGitPreservesRPCPolicyAndFencesPower(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()

	requested := make(chan struct{}, 1)
	remote := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		select {
		case requested <- struct{}{}:
		default:
		}
		http.Error(w, "offline fixture", http.StatusServiceUnavailable)
	}))
	defer remote.Close()
	ca := filepath.Join(t.TempDir(), "git-ca.pem")
	certificate := &pem.Block{Type: "CERTIFICATE", Bytes: remote.Certificate().Raw}
	if err := os.WriteFile(ca, pem.EncodeToMemory(certificate), 0o600); err != nil {
		t.Fatal(err)
	}
	git, err := gitsource.New(ctx, gitsource.Config{
		URL: remote.URL + "/fixture.git", Ref: "refs/heads/main", Path: ".", CAFile: ca, Timeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = git.Close() }()

	store := newPolicyJournal(t)
	key := manifest.Identity{Kind: manifest.InstanceKind, Project: "example", Name: "workload"}
	rev, err := store.ActivateSnapshotWithBindings(ctx, journal.Revision{}, strings.Repeat("a", 40), 1, []manifest.Identity{key})
	if err != nil {
		t.Fatal(err)
	}
	epoch := uuid.New()
	outbox, err := store.PreparePolicy(ctx, rev, epoch, []policy.Binding{ownedPolicyGrant(t, store, rev, key)})
	if err != nil {
		t.Fatal(err)
	}
	current := sourceSpec{Revision: rev, Fresh: true, graph: &graph{}}
	source := sourceController{git: git, store: store}
	offline := source.poll(ctx, nil, nil, current, rev.Commit)
	select {
	case <-requested:
	default:
		t.Fatal("Git outage fixture was not contacted")
	}
	if offline.Fresh || offline.Reason != "source_unverified" || offline.Revision != rev || offline.graph != current.graph {
		t.Fatalf("outage lost or reauthorized the last accepted snapshot: %+v", offline)
	}

	runtime := state.WrapCore(inmem.NewState())
	if err := runtime.Create(ctx, typed.NewResource[sourceSpec, sourceExtension](metadata(sourceType, sourceID), offline)); err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp("/tmp", "ops-rpc.")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	scope := brokercontrol.Scope{Deployment: uuid.New(), Member: uuid.New()}
	serverTrust, clientTrust := brokertest.PinnedTrust(t, scope)
	cfg := broker.ServiceConfig{
		StateDir: filepath.Join(dir, "state"), SocketDir: filepath.Join(dir, "workloads"),
		Epoch: epoch, InitializeState: true,
		TCPControl: &broker.TCPControlConfig{Address: address, Scope: scope, Trust: serverTrust},
	}
	for _, path := range []string{cfg.StateDir, cfg.SocketDir} {
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	brokerCtx, stopBroker := context.WithCancel(ctx)
	done := make(chan error, 1)
	started := make(chan struct{}, 1)
	go func() {
		done <- broker.Run(brokerCtx, cfg, offlineRPCProvider{}, func(string) {
			select {
			case started <- struct{}{}:
			default:
			}
		})
	}()
	select {
	case <-started:
	case err := <-done:
		stopBroker()
		t.Fatalf("broker failed to start: %v", err)
	case <-ctx.Done():
		stopBroker()
		t.Fatal("broker did not open its pinned management listener")
	}
	defer func() {
		stopBroker()
		if err := <-done; err != nil {
			t.Errorf("broker shutdown: %v", err)
		}
	}()
	client, err := brokercontrol.NewTCPClientWithTrust("https://"+address, clientTrust)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	controller := policyController{st: runtime, store: store, epoch: epoch, rpc: client}
	if result := controller.sync(ctx); result.Reason != "policy_acknowledged" || result.Revision != outbox.Revision {
		t.Fatalf("offline controller did not replay the exact RPC policy: %+v", result)
	}
	retained, err := store.PreparedPolicy(ctx, epoch)
	if err != nil || retained.Revision != outbox.Revision || !bytes.Equal(retained.Data, outbox.Data) {
		t.Fatalf("offline sync changed the durable policy: %v", err)
	}
	queue := workQueue{st: runtime, store: store, apply: true}
	if err := queue.stageGuard(ctx, key, rev); !errors.Is(err, reconcile.ErrGuard) {
		t.Fatalf("offline source authorized a new workload mutation: %v", err)
	}
}

type offlineRPCProvider struct{}

func (offlineRPCProvider) Resolve(context.Context, []string) (map[string]string, error) {
	return nil, errors.New("unexpected provider read")
}
