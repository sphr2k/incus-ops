//go:build linux || darwin

package broker

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/brokercontrol"
	pb "github.com/sphr2k/incus-ops/internal/brokercontrol/wire/v1"
	"github.com/sphr2k/incus-ops/internal/brokercontrol/wire/v1/controlpbconnect"
	"github.com/sphr2k/incus-ops/internal/policy"
)

func TestControlStatusWatchAndRevocation(t *testing.T) {
	cfg, _ := brokerFixture(t)
	cfg.ControlDir = filepath.Join(filepath.Dir(cfg.SocketDir), "c")
	if err := os.Mkdir(cfg.ControlDir, 0o750); err != nil {
		t.Fatal(err)
	}
	cfg.PolicyDir, cfg.AckDir = "", ""
	record := testRecord(bindingA, "alpha")
	firstData, first := rpcBundle(t, cfg, 1, record)
	provider := providerFunc(func(context.Context, []string) (map[string]string, error) {
		return map[string]string{"ALPHA": "synthetic-private"}, nil
	})
	s := openBroker(t, cfg, provider)
	defer func() {
		if s != nil {
			s.close()
		}
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	hub := brokercontrol.NewStatusHub(s.session)
	closeControl, err := s.startControl(ctx, cfg, hub)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if closeControl != nil {
			closeControl()
		}
	}()
	socket := filepath.Join(cfg.ControlDir, brokercontrol.SocketName)
	if mode := fileInfo(t, socket).Mode().Perm(); mode != 0o660 {
		t.Fatalf("socket mode: %o", mode)
	}
	client, err := brokercontrol.NewClient(socket)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	status, err := client.GetStatus(ctx)
	if err != nil || status.Ready {
		t.Fatalf("initial status: %v", err)
	}
	if err := client.ApplyPolicy(ctx, firstData, first); err != nil {
		t.Fatal(err)
	}
	if err := client.ApplyPolicy(ctx, firstData, first); err != nil {
		t.Fatal(err)
	}
	updates := make(chan *pb.BrokerStatus, 4)
	watchCtx, stopWatch := context.WithCancel(ctx)
	defer stopWatch()
	done := make(chan error, 1)
	go func() {
		done <- client.Watch(watchCtx, func(status *pb.BrokerStatus) {
			select {
			case updates <- status:
			case <-watchCtx.Done():
			}
		})
	}()
	next := func() *pb.BrokerStatus {
		t.Helper()
		select {
		case result := <-updates:
			return result
		case <-ctx.Done():
			t.Fatal("watch did not deliver snapshot")
			return nil
		}
	}
	ack, err := brokercontrol.Ack(next(), first, time.Now(), time.Minute)
	if err != nil || ack.Confirm(first, record.ID, time.Now(), time.Minute) != nil {
		t.Fatalf("binding not ready: %v", err)
	}
	secondData, second := rpcBundle(t, cfg, 2)
	if err := client.ApplyPolicy(ctx, secondData, second); err != nil {
		t.Fatal(err)
	}
	status = next()
	ack, err = brokercontrol.Ack(status, second, time.Now(), time.Minute)
	if err != nil || len(ack.Ready) != 0 {
		t.Fatalf("revocation not observed: %v", err)
	}
	if _, err := brokercontrol.Ack(status, first, time.Now(), time.Minute); err == nil {
		t.Fatal("stale revision accepted")
	}
	if err := client.ApplyPolicy(ctx, firstData, first); err == nil {
		t.Fatal("rollback accepted")
	}
	if status := next(); status.Ready || status.Active != nil {
		t.Fatal("failed reload exposed active policy")
	}
	stopWatch()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("watch cancellation: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("watch did not cancel")
	}
	// A new watch starts with the latest complete state even after a disconnect.
	status, err = client.GetStatus(ctx)
	if err != nil || status.Ready || status.Accepted.GetGeneration() != 2 {
		t.Fatalf("reconnect status: %v", err)
	}
	if err := client.ApplyPolicy(ctx, secondData, second); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(cfg.SocketDir, record.ID, policy.SocketFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("revoked socket remains")
	}
	oldSession := s.session
	closeControl()
	closeControl = nil
	s.close()
	s = nil
	cfg.InitializeState = false
	reopened := openBroker(t, cfg, provider)
	defer reopened.close()
	if err := reopened.reloadRPC(); err != nil {
		t.Fatal(err)
	}
	if reopened.session == oldSession || reopened.current.Revision != second {
		t.Fatal("restart lost durable revision or reused session")
	}
	thirdData, third := rpcBundle(t, cfg, 3, record)
	h := &rpcControl{StatusHub: brokercontrol.NewStatusHub(reopened.session), s: reopened}
	if _, err := h.ApplyPolicy(ctx, &pb.PolicyRequest{Revision: brokercontrol.Revision(third), CanonicalBundle: thirdData}); err == nil {
		t.Fatal("retired binding restored")
	}
}

func TestControlRejectsOverlappingDirectoryAndUnexpectedFile(t *testing.T) {
	cfg, _ := brokerFixture(t)
	s := openBroker(t, cfg, providerFunc(func(context.Context, []string) (map[string]string, error) { return nil, nil }))
	defer s.close()
	hub := brokercontrol.NewStatusHub(s.session)
	cfg.ControlDir = cfg.SocketDir
	if closeControl, err := s.startControl(t.Context(), cfg, hub); err == nil {
		closeControl()
		t.Fatal("workload socket volume accepted")
	}
	cfg.ControlDir = filepath.Join(filepath.Dir(cfg.SocketDir), "c")
	if err := os.Mkdir(cfg.ControlDir, 0o750); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(cfg.ControlDir, brokercontrol.SocketName)
	if err := os.WriteFile(file, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if closeControl, err := s.startControl(t.Context(), cfg, hub); err == nil {
		closeControl()
		t.Fatal("unexpected file accepted")
	}
	if data, err := os.ReadFile(file); err != nil || string(data) != "keep" {
		t.Fatal("unexpected file overwritten")
	}
}

func rpcBundle(t *testing.T, cfg ServiceConfig, generation uint64, records ...policy.Binding) ([]byte, policy.Revision) {
	t.Helper()
	data, revision, err := (policy.Bundle{Version: policy.Version, Epoch: cfg.Epoch, Generation: generation, Bindings: append([]policy.Binding{}, records...)}).Encode()
	if err != nil {
		t.Fatal(err)
	}
	return data, revision
}

func TestRPCImportPreservesHighWater(t *testing.T) {
	cfg, publisher := brokerFixture(t)
	record := testRecord(bindingA, "alpha")
	provider := providerFunc(func(context.Context, []string) (map[string]string, error) { return nil, nil })
	publish(t, publisher, cfg, 1, record)
	old := openBroker(t, cfg, provider)
	checkReload(t, old)
	expected := publish(t, publisher, cfg, 2)
	checkReload(t, old)
	old.close()
	cfg.InitializeState = false
	rpc := cfg
	rpc.ControlDir = filepath.Join(filepath.Dir(cfg.SocketDir), "c")
	if err := os.Mkdir(rpc.ControlDir, 0700); err != nil {
		t.Fatal(err)
	}
	rpc.PolicyDir, rpc.AckDir = "", ""
	if s, err := openService(rpc, provider); err == nil {
		s.close()
		t.Fatal("implicit import accepted")
	}
	rpc.ImportPolicyDir = cfg.PolicyDir
	publish(t, publisher, cfg, 1, record)
	if s, err := openService(rpc, provider); err == nil {
		s.close()
		t.Fatal("stale import accepted")
	}
	publish(t, publisher, cfg, 2)
	converted := openBroker(t, rpc, provider)
	if converted.current.Revision != expected || !converted.current.Retired[record.ID] {
		t.Fatal("import lost high water")
	}
	if err := converted.reloadRPC(); err != nil {
		t.Fatal(err)
	}
	converted.close()
	if s, err := openService(cfg, provider); err == nil {
		s.close()
		t.Fatal("downgrade accepted")
	}
	rpc.ImportPolicyDir = ""
	restarted := openBroker(t, rpc, provider)
	defer restarted.close()
	if err := restarted.reloadRPC(); err != nil {
		t.Fatal(err)
	}
}

func rpcControlFixture(t *testing.T) ServiceConfig {
	t.Helper()
	cfg, _ := brokerFixture(t)
	cfg.ControlDir = filepath.Join(filepath.Dir(cfg.SocketDir), "c")
	if err := os.Mkdir(cfg.ControlDir, 0o750); err != nil {
		t.Fatal(err)
	}
	cfg.PolicyDir, cfg.AckDir = "", ""
	return cfg
}

func TestControlRetryAfterPartialListenerFailure(t *testing.T) {
	cfg := rpcControlFixture(t)
	provider := providerFunc(func(context.Context, []string) (map[string]string, error) { return nil, nil })
	s := openBroker(t, cfg, provider)
	defer s.close()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	stop, err := s.startControl(ctx, cfg, brokercontrol.NewStatusHub(s.session))
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	client, err := brokercontrol.NewClient(filepath.Join(cfg.ControlDir, brokercontrol.SocketName))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	watchCtx, stopWatch := context.WithCancel(ctx)
	defer stopWatch()
	firstSnapshot := make(chan *pb.BrokerStatus, 1)
	watchDone := make(chan error, 1)
	go func() {
		watchDone <- client.Watch(watchCtx, func(status *pb.BrokerStatus) {
			select {
			case firstSnapshot <- status:
				// Stall consumption while the broker applies and retries the policy.
				<-watchCtx.Done()
			case <-watchCtx.Done():
			}
		})
	}()
	select {
	case initial := <-firstSnapshot:
		if initial.Ready || initial.Accepted != nil {
			t.Fatal("watch did not start with the empty policy observation")
		}
	case <-ctx.Done():
		t.Fatal("watch did not deliver an initial snapshot")
	}

	a, b := testRecord(bindingA, "alpha"), testRecord(bindingB, "beta")
	blocked := filepath.Join(cfg.SocketDir, b.ID)
	if err := os.WriteFile(blocked, []byte("unexpected file"), 0o600); err != nil {
		t.Fatal(err)
	}
	data, revision := rpcBundle(t, cfg, 1, a, b)
	if err := client.ApplyPolicy(ctx, data, revision); err != nil {
		t.Fatalf("durable acceptance failed: %v", err)
	}
	if mode := fileInfo(t, filepath.Join(cfg.SocketDir, a.ID, policy.SocketFile)).Mode(); mode&os.ModeSocket == 0 {
		t.Fatal("expected the first listener to start before the second failed")
	}
	status, err := client.GetStatus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if status.GetAccepted().GetHash() != revision.Hash || status.Ready || status.Active != nil || len(status.ReadyBindings) != 0 {
		t.Fatal("partially applied policy did not report acceptance without readiness")
	}
	if got, err := os.ReadFile(blocked); err != nil || string(got) != "unexpected file" {
		t.Fatalf("listener failure changed the blocking file: %v", err)
	}
	if err := os.Remove(blocked); err != nil {
		t.Fatal(err)
	}
	if err := client.ApplyPolicy(ctx, data, revision); err != nil {
		t.Fatalf("retry of accepted revision failed: %v", err)
	}
	status, err = client.GetStatus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	ack, err := brokercontrol.Ack(status, revision, now, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	for _, binding := range []policy.Binding{a, b} {
		if err := ack.Confirm(revision, binding.ID, now, time.Minute); err != nil {
			t.Fatalf("binding %s was not ready after retry: %v", binding.ID, err)
		}
	}
	stopWatch()
	select {
	case err := <-watchDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("watch cancellation: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("stalled watch did not stop")
	}

	reconnectCtx, stopReconnect := context.WithCancel(ctx)
	defer stopReconnect()
	var reconnected *pb.BrokerStatus
	err = client.Watch(reconnectCtx, func(snapshot *pb.BrokerStatus) {
		reconnected = snapshot
		stopReconnect()
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("reconnected watch: %v", err)
	}
	if reconnected == nil || !reconnected.Ready || reconnected.GetActive().GetHash() != revision.Hash {
		t.Fatal("reconnected watch did not start with the complete ready revision")
	}

}

func TestControlRetryAfterLostAcceptanceReceipt(t *testing.T) {
	cfg := rpcControlFixture(t)
	provider := providerFunc(func(context.Context, []string) (map[string]string, error) { return nil, nil })
	s := openBroker(t, cfg, provider)
	defer s.close()

	socket := filepath.Join(cfg.ControlDir, brokercontrol.SocketName)
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	handler := brokercontrol.Handler(&rpcControl{StatusHub: brokercontrol.NewStatusHub(s.session), s: s})
	var dropReceipt atomic.Bool
	dropReceipt.Store(true)
	discarded := make(chan int, 1)
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == controlpbconnect.BrokerControlApplyPolicyProcedure && dropReceipt.Swap(false) {
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, r)
			discarded <- recorder.Code
			// Abort the HTTP connection after dispatch but before sending the receipt.
			panic(http.ErrAbortHandler)
		}
		handler.ServeHTTP(w, r)
	})}
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	defer func() {
		if err := server.Close(); err != nil {
			t.Error(err)
		}
		if err := <-serverDone; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("serve: %v", err)
		}
	}()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	client, err := brokercontrol.NewClient(socket)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	record := testRecord(bindingA, "alpha")
	data, revision := rpcBundle(t, cfg, 1, record)
	if err := client.ApplyPolicy(ctx, data, revision); err == nil {
		t.Fatal("client received the discarded receipt")
	}
	select {
	case code := <-discarded:
		if code != http.StatusOK {
			t.Fatalf("broker rejected the first request before the response was dropped: HTTP %d", code)
		}
	case <-ctx.Done():
		t.Fatal("first request did not reach the broker")
	}
	persisted, err := policy.ReadFile(s.stateDir, stateFile, maxStateSize)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.ApplyPolicy(ctx, data, revision); err != nil {
		t.Fatal(err)
	}
	got, err := policy.ReadFile(s.stateDir, stateFile, maxStateSize)
	if err != nil || string(got) != string(persisted) {
		t.Fatalf("retry changed durable acceptance: %v", err)
	}
	status, err := client.GetStatus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	ack, err := brokercontrol.Ack(status, revision, now, time.Minute)
	if err != nil || ack.Confirm(revision, record.ID, now, time.Minute) != nil {
		t.Fatalf("binding was not ready after receipt retry: %v", err)
	}
}

func TestControlFencesConflictingPolicyAndKeepsHighWater(t *testing.T) {
	cfg := rpcControlFixture(t)
	provider := providerFunc(func(context.Context, []string) (map[string]string, error) { return nil, nil })
	s := openBroker(t, cfg, provider)
	defer s.close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	stop, err := s.startControl(ctx, cfg, brokercontrol.NewStatusHub(s.session))
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	client, err := brokercontrol.NewClient(filepath.Join(cfg.ControlDir, brokercontrol.SocketName))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	record := testRecord(bindingA, "alpha")
	valid, accepted := rpcBundle(t, cfg, 2, record)
	foreign := cfg
	foreign.Epoch = uuid.New()
	wrongEpoch, wrongEpochRevision := rpcBundle(t, foreign, 3, record)
	equivocated, equivocatedRevision := rpcBundle(t, cfg, 2)
	older, olderRevision := rpcBundle(t, cfg, 1, record)
	for _, test := range []struct {
		name     string
		data     []byte
		revision policy.Revision
	}{
		{"older generation", older, olderRevision},
		{"foreign epoch", wrongEpoch, wrongEpochRevision},
		{"same generation different digest", equivocated, equivocatedRevision},
		{"wire digest differs from policy", equivocated, accepted},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := client.ApplyPolicy(ctx, valid, accepted); err != nil {
				t.Fatal(err)
			}
			before, err := policy.ReadFile(s.stateDir, stateFile, maxStateSize)
			if err != nil {
				t.Fatal(err)
			}
			if err := client.ApplyPolicy(ctx, test.data, test.revision); err == nil {
				t.Fatal("conflicting policy accepted")
			}
			status, err := client.GetStatus(ctx)
			if err != nil || status.Ready || status.Active != nil || status.GetAccepted().GetHash() != accepted.Hash {
				t.Fatalf("conflicting policy did not fence the retained revision: %v", err)
			}
			after, err := policy.ReadFile(s.stateDir, stateFile, maxStateSize)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatalf("conflicting policy changed durable high-water state: %v", err)
			}
			if _, err := os.Lstat(filepath.Join(cfg.SocketDir, record.ID, policy.SocketFile)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("conflicting policy left the old workload socket active: %v", err)
			}
		})
	}
}

func TestControlRestartFailsClosedWithoutValidState(t *testing.T) {
	for _, missing := range []bool{false, true} {
		name := "corrupt policy in high-water"
		if missing {
			name = "missing high-water"
		}
		t.Run(name, func(t *testing.T) {
			cfg := rpcControlFixture(t)
			provider := providerFunc(func(context.Context, []string) (map[string]string, error) { return nil, nil })
			s := openBroker(t, cfg, provider)
			record := testRecord(bindingA, "alpha")
			data, rev := rpcBundle(t, cfg, 1, record)
			rpc := &rpcControl{StatusHub: brokercontrol.NewStatusHub(s.session), s: s}
			_, err := rpc.ApplyPolicy(t.Context(), &pb.PolicyRequest{Revision: brokercontrol.Revision(rev), CanonicalBundle: data})
			if err != nil {
				s.close()
				t.Fatal(err)
			}
			if missing {
				err = s.stateDir.Remove(stateFile)
			} else {
				state := s.current
				// Keep the accepted revision and replace only the stored canonical bytes.
				state.Policy, _ = rpcBundle(t, cfg, 1)
				err = s.saveState(state)
			}
			s.close()
			if err != nil {
				t.Fatal(err)
			}
			cfg.InitializeState = false
			other, err := openService(cfg, provider)
			if other != nil {
				other.close()
			}
			if other != nil || !errors.Is(err, errHighWater) {
				t.Fatalf("invalid state did not prevent RPC broker startup: %v", err)
			}
		})
	}
}

func TestControlStalledWatchWriteDoesNotBlockPolicy(t *testing.T) {
	cfg := rpcControlFixture(t)
	s := openBroker(t, cfg, providerFunc(func(context.Context, []string) (map[string]string, error) { return nil, nil }))
	defer s.close()
	socket := filepath.Join(cfg.ControlDir, brokercontrol.SocketName)
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	hub := brokercontrol.NewStatusHub(s.session)
	handler := brokercontrol.Handler(&rpcControl{StatusHub: hub, s: s})
	blocked := make(chan struct{})
	var stall atomic.Bool
	stall.Store(true)
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == controlpbconnect.BrokerControlWatchStatusProcedure && stall.Swap(false) {
			handler.ServeHTTP(&stalledWatchWriter{ResponseWriter: w, ctx: r.Context(), blocked: blocked}, r)
			return
		}
		handler.ServeHTTP(w, r)
	})}
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	defer func() {
		_ = server.Close()
		if err := <-served; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("serve: %v", err)
		}
	}()
	client, err := brokercontrol.NewClient(socket)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	watchCtx, disconnect := context.WithCancel(ctx)
	defer disconnect()
	done := make(chan error, 1)
	go func() { done <- client.Watch(watchCtx, func(*pb.BrokerStatus) {}) }()
	select {
	case <-blocked:
	case err := <-done:
		t.Fatalf("watch exited before the server write stalled: %v", err)
	case <-ctx.Done():
		t.Fatal("watch never reached the stalled server write")
	}

	record := testRecord(bindingA, "alpha")
	data, revision := rpcBundle(t, cfg, 1, record)
	if err := client.ApplyPolicy(ctx, data, revision); err != nil {
		t.Fatalf("stalled watch blocked policy publication: %v", err)
	}
	status, err := client.GetStatus(ctx)
	if err != nil || !status.GetReady() || status.GetActive().GetHash() != revision.Hash {
		t.Fatalf("stalled watch blocked current status: %v", err)
	}
	disconnect()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("watch did not stop on disconnect: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("stalled watch did not stop")
	}

	nextCtx, stopNext := context.WithCancel(ctx)
	defer stopNext()
	var initial *pb.BrokerStatus
	err = client.Watch(nextCtx, func(snapshot *pb.BrokerStatus) {
		initial = snapshot
		stopNext()
	})
	if !errors.Is(err, context.Canceled) || !initial.GetReady() || initial.GetActive().GetHash() != revision.Hash {
		t.Fatalf("watch reconnect failed to deliver the current ready snapshot: %v", err)
	}
}

type stalledWatchWriter struct {
	http.ResponseWriter
	ctx     context.Context
	blocked chan struct{}
}

func (w *stalledWatchWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *stalledWatchWriter) Flush() {
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *stalledWatchWriter) Write([]byte) (int, error) {
	select {
	case <-w.blocked:
	default:
		close(w.blocked)
	}
	<-w.ctx.Done()
	return 0, w.ctx.Err()
}
