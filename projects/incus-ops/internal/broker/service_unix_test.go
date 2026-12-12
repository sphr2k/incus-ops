//go:build linux || darwin

package broker

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/bootstrap"
	"github.com/sphr2k/incus-ops/internal/brokercontrol"
	pb "github.com/sphr2k/incus-ops/internal/brokercontrol/wire/v1"
	"github.com/sphr2k/incus-ops/internal/policy"
)

func TestBrokerPolicyRevocationReplayAndRestart(t *testing.T) {
	cfg := rpcControlFixture(t)
	a, b := testRecord(bindingA, "alpha"), testRecord(bindingB, "beta")
	provider := providerFunc(func(context.Context, []string) (map[string]string, error) {
		return map[string]string{"ALPHA": "synthetic"}, nil
	})
	s := openBroker(t, cfg, provider)
	// Match the permissions left by mkdir with a restrictive umask.
	if err := os.Mkdir(filepath.Join(cfg.SocketDir, a.ID), 0o700); err != nil {
		t.Fatal(err)
	}
	first := applyTestPolicy(t, s, cfg, 1, a, b)
	checkAck(t, s, first, a.ID)
	checkAck(t, s, first, b.ID)
	if mode := fileInfo(t, filepath.Join(cfg.SocketDir, a.ID)).Mode().Perm(); mode != 0o750 {
		t.Fatalf("shared-group traversal mode = %o, want 750", mode)
	}
	if code, got := resolveUnix(t, cfg.SocketDir, a.ID); code != http.StatusOK || got.Generation != 1 || got.Env["VALUE"] != "synthetic" {
		t.Fatal("first binding did not resolve")
	}
	bDir := fileInfo(t, filepath.Join(cfg.SocketDir, b.ID))
	bSocket := fileInfo(t, filepath.Join(cfg.SocketDir, b.ID, policy.SocketFile))

	second := applyTestPolicy(t, s, cfg, 2, b)
	checkAck(t, s, second, b.ID)
	ack, _, _, _ := s.rpcStatus()
	if ack.Confirm(second, a.ID, time.Now(), time.Minute) == nil {
		t.Fatal("acknowledgment includes a revoked binding")
	}
	if _, err := os.Lstat(filepath.Join(cfg.SocketDir, a.ID, policy.SocketFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("revoked listener left a reachable socket path")
	}
	if current := fileInfo(t, filepath.Join(cfg.SocketDir, b.ID, policy.SocketFile)); !os.SameFile(bSocket, current) {
		t.Fatal("unrelated listener was rebound on policy change")
	}
	if code, got := resolveUnix(t, cfg.SocketDir, b.ID); code != http.StatusOK || got.Generation != 2 {
		t.Fatal("unchanged listener did not advance to the acknowledged generation")
	}

	// Simulate process exit without the broker's socket cleanup.
	old := s.listeners[b.ID]
	if err := old.server.Close(); err != nil {
		t.Fatal(err)
	}
	await(t, old.done)
	_ = old.dir.Close()
	s.closeFiles()
	cfg.InitializeState = false
	s = openBroker(t, cfg, provider)
	defer s.close()
	if err := s.reloadRPC(); err != nil {
		t.Fatal(err)
	}
	checkAck(t, s, second, b.ID)
	if current := fileInfo(t, filepath.Join(cfg.SocketDir, b.ID)); !os.SameFile(current, bDir) {
		t.Fatal("broker restart replaced a mounted directory")
	}

	for _, invalid := range []struct {
		generation uint64
		bindings   []policy.Binding
	}{
		{1, []policy.Binding{a, b}},
		{3, []policy.Binding{a, b}},
		{2, []policy.Binding{a}},
	} {
		data, revision := rpcBundle(t, cfg, invalid.generation, invalid.bindings...)
		if err := applyTestSnapshot(t.Context(), s, data, revision); err == nil {
			t.Fatal("restart allowed an older, retired, or equivocated policy")
		}
	}

}

func TestBrokerCancelsFetchBeforeRevocationAck(t *testing.T) {
	cfg := rpcControlFixture(t)
	record := testRecord(bindingA, "alpha")
	started, cancelled := make(chan context.Context, 1), make(chan struct{})
	provider := providerFunc(func(ctx context.Context, _ []string) (map[string]string, error) {
		started <- ctx
		<-ctx.Done()
		close(cancelled)
		return map[string]string{"ALPHA": "synthetic-private"}, nil
	})
	s := openBroker(t, cfg, provider)
	defer s.close()
	applyTestPolicy(t, s, cfg, 1, record)
	client := policyUnixClient(t, cfg.SocketDir, record.ID)
	result := make(chan *http.Response, 1)
	go func() {
		response, _ := client.Post("http://unix/v1/resolve", "application/json", strings.NewReader("{}"))
		result <- response
	}()
	var requestCtx context.Context
	select {
	case requestCtx = <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("provider request did not start")
	}
	revision := applyTestPolicy(t, s, cfg, 2)
	if requestCtx.Err() == nil {
		t.Fatal("revocation ACK preceded provider context cancellation")
	}
	await(t, cancelled)
	select {
	case response := <-result:
		if response != nil {
			defer func() { _ = response.Body.Close() }()
			if response.StatusCode == http.StatusOK {
				t.Fatal("revoked request returned a secret response")
			}
		}
	case <-time.After(5 * time.Second):
		t.Fatal("revoked request did not end")
	}
	ack, _, _, _ := s.rpcStatus()
	if ack.Revision != revision || len(ack.Ready) != 0 {
		t.Fatal("empty policy was not acknowledged after revocation")
	}
}

func TestBrokerRejectsAnotherEpochAndUnexpectedSocketPath(t *testing.T) {
	cfg := rpcControlFixture(t)
	provider := providerFunc(func(context.Context, []string) (map[string]string, error) { return nil, nil })
	record := testRecord(bindingA, "alpha")
	s := openBroker(t, cfg, provider)
	socketDir := filepath.Join(cfg.SocketDir, record.ID)
	if err := os.Mkdir(socketDir, 0o750); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(socketDir, policy.SocketFile)
	if err := os.WriteFile(path, []byte("unexpected"), 0o600); err != nil {
		t.Fatal(err)
	}
	revision := applyTestPolicy(t, s, cfg, 1, record)
	if ack, _, _, _ := s.rpcStatus(); ack.Revision == revision {
		t.Fatal("unexpected file was accepted as a ready socket")
	}
	if other, err := openService(cfg, provider); other != nil || !errors.Is(err, errVolumes) {
		t.Fatal("second broker acquired locked volumes")
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "unexpected" {
		t.Fatal("broker changed unrelated data")
	}
	s.close()
	cfg.InitializeState = false
	cfg.Epoch = uuid.New()
	if other, err := openService(cfg, provider); other != nil || !errors.Is(err, errHighWater) {
		t.Fatal("broker silently accepted a different epoch")
	}
	cfg.InitializeState = true
	if other, err := openService(cfg, provider); other != nil || !errors.Is(err, errHighWater) {
		t.Fatal("bootstrap overwrote existing state")
	}
}

func rpcControlFixture(t *testing.T) ServiceConfig {
	t.Helper()
	base, err := os.MkdirTemp("/tmp", "iop.")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	cfg := ServiceConfig{
		ControlDir: filepath.Join(base, "c"),
		StateDir:   filepath.Join(base, "s"), SocketDir: filepath.Join(base, "l"),
		Epoch: uuid.New(), InitializeState: true,
	}
	for _, path := range []string{cfg.ControlDir, cfg.StateDir, cfg.SocketDir} {
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return cfg
}

func TestInitializingBrokerReopensItsOwnStateAfterARestart(t *testing.T) {
	// A member broker always starts with -initialize-state and no bootstrap
	// identity; its kept state volume must survive a restart or a roll.
	cfg := rpcControlFixture(t)
	provider := providerFunc(func(context.Context, []string) (map[string]string, error) { return nil, nil })
	first := openBroker(t, cfg, provider)
	revision := applyTestPolicy(t, first, cfg, 1, testRecord("one", "web"))
	first.close()
	reopened := openBroker(t, cfg, provider)
	if reopened.current.Revision != revision {
		t.Fatalf("restart lost the high-water: %+v, want %+v", reopened.current.Revision, revision)
	}
	reopened.close()
	cfg.Epoch = uuid.New()
	if other, err := openService(cfg, provider); other != nil || !errors.Is(err, errHighWater) {
		t.Fatal("initialization accepted the state of another epoch")
	}
}

func TestBootstrapKeepsPreviouslyInitializedBrokerState(t *testing.T) {
	cfg := rpcControlFixture(t)
	cfg.BootstrapIdentity = strings.Repeat("a", 64)
	provider := providerFunc(func(context.Context, []string) (map[string]string, error) { return nil, nil })
	manager := openBroker(t, cfg, provider)
	if err := policy.WriteFile(manager.stateDir, bootstrap.ReadyFile, []byte(cfg.BootstrapIdentity+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	manager.close()
	openBroker(t, cfg, provider).close()
	if err := os.Remove(filepath.Join(cfg.StateDir, stateFile)); err != nil {
		t.Fatal(err)
	}
	if reopened, err := openService(cfg, provider); !errors.Is(err, errHighWater) {
		if reopened != nil {
			reopened.close()
		}
		t.Fatalf("bootstrap silently reset previously initialized broker state: %v", err)
	}
}

func testRecord(id, instance string) policy.Binding {
	return policy.Binding{ID: id, ResourceID: uuid.New(), Project: "example", Instance: instance, Provider: policy.Doppler, Env: map[string]string{"VALUE": "ALPHA"}}
}

func applyTestPolicy(t *testing.T, s *service, cfg ServiceConfig, generation uint64, bindings ...policy.Binding) policy.Revision {
	t.Helper()
	data, revision := rpcBundle(t, cfg, generation, bindings...)
	if err := applyTestSnapshot(t.Context(), s, data, revision); err != nil {
		t.Fatal(err)
	}
	return revision
}

func applyTestSnapshot(ctx context.Context, s *service, data []byte, revision policy.Revision) error {
	handler := rpcControl{StatusHub: brokercontrol.NewStatusHub(s.session), s: s}
	_, err := handler.ApplyPolicy(ctx, &pb.PolicyRequest{Revision: brokercontrol.Revision(revision), CanonicalBundle: data})
	return err
}

func openBroker(t *testing.T, cfg ServiceConfig, provider Provider) *service {
	t.Helper()
	manager, err := openService(cfg, provider)
	if err != nil {
		t.Fatal(err)
	}
	return manager
}

func checkAck(t *testing.T, manager *service, revision policy.Revision, id string) {
	t.Helper()
	ack, _, _, _ := manager.rpcStatus()
	if ack.Confirm(revision, id, time.Now(), time.Minute) != nil {
		t.Fatal("broker did not acknowledge the exact policy and binding")
	}
}

func fileInfo(t *testing.T, path string) os.FileInfo {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info
}

func policyUnixClient(t *testing.T, root, id string) *http.Client {
	t.Helper()
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var dialer net.Dialer
		return dialer.DialContext(ctx, "unix", filepath.Join(root, id, policy.SocketFile))
	}}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport, Timeout: 5 * time.Second}
}

func resolveUnix(t *testing.T, root, id string) (int, policy.Resolution) {
	t.Helper()
	response := post(t, policyUnixClient(t, root, id), "{}")
	defer func() { _ = response.Body.Close() }()
	var value policy.Resolution
	if err := json.NewDecoder(response.Body).Decode(&value); err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, value
}
