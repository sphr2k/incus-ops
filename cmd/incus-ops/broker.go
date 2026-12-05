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

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/broker"
	"github.com/sphr2k/incus-ops/internal/telemetry"
)

func runBroker(args []string, stdout, stderr io.Writer) int {
	var config broker.ServiceConfig
	var epoch, token string
	flags := flag.NewFlagSet("broker run", flag.ContinueOnError)
	flags.SetOutput(stderr)
	metricsAddress := flags.String("metrics-listen", "", "Private IP and port for optional Prometheus metrics")
	flags.StringVar(&config.ControlDir, "control-dir", "", "optional dedicated broker management status socket volume")
	flags.StringVar(&config.PolicyDir, "policy-dir", "", "read-only policy volume")
	flags.StringVar(&config.AckDir, "ack-dir", "", "writable acknowledgment volume")
	flags.StringVar(&config.StateDir, "state-dir", "", "private high-water state volume")
	flags.StringVar(&config.SocketDir, "socket-dir", "", "writable socket volume with one read-only subpath per workload")
	flags.StringVar(&config.RegistrySocketDir, "registry-socket-dir", "", "private management-only RegistryAuth socket volume")
	flags.StringVar(&config.RegistryAllowlist, "registry-allowlist", "", "private operator allowlist for RegistryAuth projections")
	flags.StringVar(&epoch, "epoch", "", "UUID assigned at bootstrap")
	flags.StringVar(&token, "token-file", "", "absolute path to the private Doppler service token file")
	flags.StringVar(&config.CredentialsDir, "credentials-dir", "", "Absolute root with read-only mounts named by declared credential volume")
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
	for _, path := range []string{config.PolicyDir, config.AckDir, config.StateDir, config.SocketDir} {
		if !filepath.IsAbs(path) {
			_, _ = fmt.Fprintln(stderr, "broker requires absolute paths for its four volumes and credential file")
			return 2
		}
	}
	if config.ControlDir != "" && !filepath.IsAbs(config.ControlDir) {
		_, _ = fmt.Fprintln(stderr, "broker control directory must be absolute")
		return 2
	}
	if (token == "" && config.CredentialsDir == "") || (token != "" && !filepath.IsAbs(token)) ||
		(config.CredentialsDir != "" && !filepath.IsAbs(config.CredentialsDir)) {
		_, _ = fmt.Fprintln(stderr, "broker requires an absolute credential root or Doppler token file")
		return 2
	}
	var err error
	config.Epoch, err = uuid.Parse(epoch)
	if flags.NArg() != 0 || err != nil || config.Epoch == uuid.Nil {
		_, _ = fmt.Fprintln(stderr, "broker requires a bootstrap epoch UUID and no positional arguments")
		return 2
	}
	var provider broker.Provider
	if token != "" {
		doppler, err := broker.OpenDoppler(token)
		if err != nil {
			_, _ = fmt.Fprintln(stderr, err)
			return 1
		}
		provider = doppler
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if *metricsAddress != "" {
		config.Metrics = telemetry.NewBroker()
		defer telemetry.Start(ctx, *metricsAddress, config.Metrics.Handler(), stderr)()
	}
	err = broker.Run(ctx, config, provider, func(status string) {
		_, _ = fmt.Fprintln(stdout, status)
	})
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}
