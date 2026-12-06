// The migration fixture alone starts a file-transport service. Released
// commands use RPC and can only read a legacy policy for one-way migration.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/broker"
)

func main() {
	if len(os.Args) != 2 {
		os.Exit(2)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	cfg := broker.ServiceConfig{
		PolicyDir: "/ops-old-policy", AckDir: "/ops-old-ack", StateDir: "/ops-migrate-state",
		SocketDir: "/ops-migrate-socket", CredentialsDir: "/ops-credentials",
		Epoch: uuid.MustParse(os.Args[1]), InitializeState: true,
	}
	if err := broker.Run(ctx, cfg, nil, nil); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
