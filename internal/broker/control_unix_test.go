//go:build linux || darwin

package broker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sphr2k/incus-ops/internal/brokercontrol"
	pb "github.com/sphr2k/incus-ops/internal/brokercontrol/wire/v1"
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
