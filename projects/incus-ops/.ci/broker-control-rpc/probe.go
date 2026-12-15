package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/incusapi"
)

func main() {
	if err := verify(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func verify() error {
	if len(os.Args) != 7 {
		return fmt.Errorf("expected TLS directory, epoch, broker URL, deployment, member and pin")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cfg := incusapi.Config{Endpoint: "https://127.0.0.1:8443", Project: "default"}
	for name, target := range map[string]*string{"server.crt": &cfg.ServerCertPEM, "client.crt": &cfg.ClientCertPEM, "client.key": &cfg.ClientKeyPEM} {
		raw, err := os.ReadFile(filepath.Join(os.Args[1], name))
		if err != nil {
			return err
		}
		*target = string(raw)
	}
	client, err := incusapi.Connect(ctx, cfg)
	if err != nil {
		return err
	}
	defer client.Close()
	writer, err := incusapi.NewWriter(client)
	if err != nil {
		return err
	}
	epoch := uuid.MustParse(os.Args[2])
	probe := incusapi.BrokerControlTCPProbe{
		URL: os.Args[3], Deployment: uuid.MustParse(os.Args[4]), Member: uuid.MustParse(os.Args[5]),
		SelfSigned: true, KeyPath: "/ops-reconciler-control/reconciler.key", BrokerPins: []string{os.Args[6]},
	}
	for _, check := range []struct {
		uid, gid uint32
		epoch    uuid.UUID
		ready    bool
	}{
		{65532, 65532, epoch, true},
		{65532, 65532, uuid.New(), false},
		{65531, 65531, epoch, false},
	} {
		ready, err := writer.ProbeBrokerControlTCP(ctx, "reconciler", check.uid, check.gid, check.epoch, probe)
		if err != nil || ready != check.ready {
			return fmt.Errorf("native readiness probe for uid %d: ready=%t, want %t, error: %v", check.uid, ready, check.ready, err)
		}
	}
	fmt.Println("Verified the native bootstrap readiness API with the configured UID/GID, and denial for the wrong epoch or user.")
	return nil
}
