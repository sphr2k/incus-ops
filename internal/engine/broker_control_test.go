package engine

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/sphr2k/incus-ops/internal/brokercontrol"
	"github.com/sphr2k/incus-ops/internal/policy"
)

func TestBrokerAckRPCNeverFallsBackToFile(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	r := policy.Revision{Epoch: uuid.New(), Generation: 1, Hash: strings.Repeat("a", 64)}
	ack := policy.Ack{Version: policy.Version, Revision: r, Ready: []string{}, RefreshedAt: time.Now()}
	raw, err := json.Marshal(ack)
	if err != nil {
		t.Fatal(err)
	}
	if err := policy.WriteFile(root, policy.AckFile, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readBrokerAck(t.Context(), nil, root, r); err != nil {
		t.Fatal(err)
	}
	client, err := brokercontrol.NewClient(filepath.Join(root.Name(), "missing.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if _, err := readBrokerAck(t.Context(), client, root, r); err == nil {
		t.Fatal("disconnected RPC fell back to file")
	}
}
