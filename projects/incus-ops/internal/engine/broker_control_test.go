package engine

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/brokercontrol"
	pb "github.com/sphr2k/incus-ops/internal/brokercontrol/wire/v1"
	"github.com/sphr2k/incus-ops/internal/brokercontrol/wire/v1/controlpbconnect"
	"github.com/sphr2k/incus-ops/internal/policy"
)

func TestBrokerAckRequiresLiveSocket(t *testing.T) {
	dir := testControlDir(t)
	client, err := brokercontrol.NewClient(filepath.Join(dir, brokercontrol.SocketName))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	revision := policy.Revision{Epoch: uuid.New(), Generation: 1, Hash: strings.Repeat("a", 64)}
	if _, err := readBrokerAck(t.Context(), client, revision); !errors.Is(err, brokercontrol.ErrInvalidStatus) {
		t.Fatalf("disconnected broker returned an acknowledgment: %v", err)
	}
}

type testBrokerControl struct {
	controlpbconnect.UnimplementedBrokerControlHandler
	hub   *brokercontrol.StatusHub
	apply func(*pb.PolicyRequest) (*pb.PolicyReceipt, error)
}

func (f testBrokerControl) GetStatus(ctx context.Context, req *pb.StatusRequest) (*pb.BrokerStatus, error) {
	if f.hub == nil {
		return f.UnimplementedBrokerControlHandler.GetStatus(ctx, req)
	}
	return f.hub.GetStatus(ctx, req)
}

func (f testBrokerControl) ApplyPolicy(ctx context.Context, req *pb.PolicyRequest) (*pb.PolicyReceipt, error) {
	if f.apply == nil {
		return f.UnimplementedBrokerControlHandler.ApplyPolicy(ctx, req)
	}
	return f.apply(req)
}

func testControlDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "iop-control.")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func startTestBrokerControl(t *testing.T, dir string, fixture controlpbconnect.BrokerControlHandler) *brokercontrol.Client {
	t.Helper()
	socket := filepath.Join(dir, brokercontrol.SocketName)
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
	return client
}
