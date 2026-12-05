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
)

func TestControlStatusWatchAndRevocation(t *testing.T) {
	cfg, publisher := brokerFixture(t)
	cfg.ControlDir = filepath.Join(filepath.Dir(cfg.SocketDir), "c")
	if err := os.Mkdir(cfg.ControlDir, 0o750); err != nil {
		t.Fatal(err)
	}
	record := testRecord(bindingA, "alpha")
	first := publish(t, publisher, cfg, 1, record)
	provider := providerFunc(func(context.Context, []string) (map[string]string, error) {
		return map[string]string{"ALPHA": "synthetic-private"}, nil
	})
	s := openBroker(t, cfg, provider)
	defer s.close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	hub := brokercontrol.NewStatusHub(s.session)
	closeControl, err := s.startControl(ctx, cfg, hub)
	if err != nil {
		t.Fatal(err)
	}
	defer closeControl()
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
	checkReload(t, s)
	s.publishControl(hub, nil)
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
	second := publish(t, publisher, cfg, 2)
	checkReload(t, s)
	s.publishControl(hub, nil)
	status = next()
	ack, err = brokercontrol.Ack(status, second, time.Now(), time.Minute)
	if err != nil || len(ack.Ready) != 0 {
		t.Fatalf("revocation not observed: %v", err)
	}
	if _, err := brokercontrol.Ack(status, first, time.Now(), time.Minute); err == nil {
		t.Fatal("stale revision accepted")
	}
	publish(t, publisher, cfg, 1, record)
	reloadErr := s.reload()
	if !errors.Is(reloadErr, errPolicy) {
		t.Fatal("rollback accepted")
	}
	s.publishControl(hub, reloadErr)
	if status := next(); status.Ready || status.Active != nil {
		t.Fatal("failed reload exposed active policy")
	}
	stopWatch()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("watch did not cancel")
	}
	// A new watch starts with the latest complete state even after a disconnect.
	status, err = client.GetStatus(ctx)
	if err != nil || status.Ready || status.Accepted.GetGeneration() != 2 {
		t.Fatalf("reconnect status: %v", err)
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
