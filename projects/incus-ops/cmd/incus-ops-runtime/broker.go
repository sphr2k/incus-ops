package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/broker"
	"github.com/sphr2k/incus-ops/internal/brokercontrol"
	"github.com/sphr2k/incus-ops/internal/telemetry"
)

func runBroker(args []string, stdout, stderr io.Writer) int {
	var config broker.ServiceConfig
	var epoch string
	var control tcpControlFlags
	flags := flag.NewFlagSet("broker run", flag.ContinueOnError)
	flags.SetOutput(stderr)
	control.register(flags)
	metricsAddress := flags.String("metrics-listen", "", "Private IP and port for optional Prometheus metrics")
	flags.StringVar(&config.StateDir, "state-dir", "", "private high-water state volume")
	flags.StringVar(&config.SocketDir, "socket-dir", "", "writable socket volume with one read-only subpath per workload")
	flags.StringVar(&epoch, "epoch", "", "UUID assigned at bootstrap")
	// The broker holds no provider credential and serves only material the
	// reconciler pushed. A role started before the credential cutover still
	// carries these arguments; they are accepted and ignored.
	var retired string
	for _, name := range []string{"token-file", "credentials-dir", "cert-export-dir", "registry-socket-dir", "registry-allowlist"} {
		flags.StringVar(&retired, name, "", "Ignored; the reconciler holds every provider credential")
	}
	flags.BoolVar(&config.InitializeState, "initialize-state", false, "bootstrap an empty private state and socket volume")
	flags.StringVar(&config.BootstrapIdentity, "bootstrap-identity", "", "Record broker readiness for this management configuration")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if err := telemetry.ValidateAddress(*metricsAddress); err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 2
	}
	for _, path := range []string{config.StateDir, config.SocketDir} {
		if !filepath.IsAbs(path) {
			_, _ = fmt.Fprintln(stderr, "broker requires absolute paths for its state and socket volumes")
			return 2
		}
	}
	var err error
	config.Epoch, err = uuid.Parse(epoch)
	if flags.NArg() != 0 || err != nil || config.Epoch == uuid.Nil {
		_, _ = fmt.Fprintln(stderr, "broker requires a bootstrap epoch UUID and no positional arguments")
		return 2
	}
	config.TCPControl, err = control.config()
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 2
	}
	if config.TCPControl == nil {
		_, _ = fmt.Fprintln(stderr, "broker runtime requires pinned TCP control")
		return 2
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if *metricsAddress != "" {
		config.Metrics = telemetry.NewBroker()
		defer telemetry.Start(ctx, *metricsAddress, config.Metrics.Handler(), stderr)()
	}
	err = broker.Run(ctx, config, nil, func(status string) {
		_, _ = fmt.Fprintln(stdout, status)
	})
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

// The bootstrap workstation invokes this fixed exit-code-only readiness probe
// inside the reconciler as its configured non-root UID/GID.
func runBrokerReady(args []string, stderr io.Writer) int {
	flags := flag.NewFlagSet("broker ready", flag.ContinueOnError)
	flags.SetOutput(stderr)
	var control tcpControlFlags
	control.registerClient(flags)
	rawEpoch := flags.String("epoch", "", "expected policy epoch")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	epoch, err := uuid.Parse(*rawEpoch)
	if err != nil || epoch == uuid.Nil || flags.NArg() != 0 {
		return 2
	}
	client, err := control.client()
	if err != nil || client == nil {
		_, _ = fmt.Fprintln(stderr, "broker readiness requires valid TCP control settings")
		return 2
	}
	defer client.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	status, err := client.GetStatus(ctx)
	if err != nil {
		return 1
	}
	if _, _, err := brokercontrol.ScopedCurrent(status, client.Scope(), epoch, time.Now(), 20*time.Second); err != nil {
		return 1
	}
	return 0
}
