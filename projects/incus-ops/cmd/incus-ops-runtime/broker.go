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
	var epoch, token string
	var control tcpControlFlags
	flags := flag.NewFlagSet("broker run", flag.ContinueOnError)
	flags.SetOutput(stderr)
	control.register(flags)
	metricsAddress := flags.String("metrics-listen", "", "Private IP and port for optional Prometheus metrics")
	flags.StringVar(&config.ControlDir, "control-dir", "", "dedicated broker management socket volume")
	flags.StringVar(&config.ImportPolicyDir, "import-policy-dir", "", "explicit read-only legacy policy import for RPC migration")
	flags.StringVar(&config.StateDir, "state-dir", "", "private high-water state volume")
	flags.StringVar(&config.SocketDir, "socket-dir", "", "writable socket volume with one read-only subpath per workload")
	flags.StringVar(&config.RegistrySocketDir, "registry-socket-dir", "", "private management-only RegistryAuth socket volume")
	flags.StringVar(&config.RegistryAllowlist, "registry-allowlist", "", "private operator allowlist for RegistryAuth projections")
	flags.StringVar(&epoch, "epoch", "", "UUID assigned at bootstrap")
	flags.StringVar(&token, "token-file", "", "absolute path to the private Doppler service token file")
	flags.StringVar(&config.CredentialsDir, "credentials-dir", "", "Absolute root with read-only mounts named by declared credential volume")
	flags.StringVar(&config.CertExportDir, "cert-export-dir", "", "Absolute read-only certificate export directory mounted from reconcile")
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
	for _, path := range []string{config.StateDir, config.SocketDir, config.ControlDir} {
		if !filepath.IsAbs(path) {
			_, _ = fmt.Fprintln(stderr, "broker requires absolute paths for its control, state and socket volumes")
			return 2
		}
	}
	if (!control.anySet() && token == "" && config.CredentialsDir == "") || (token != "" && !filepath.IsAbs(token)) ||
		(config.CredentialsDir != "" && !filepath.IsAbs(config.CredentialsDir)) ||
		(config.CertExportDir != "" && !filepath.IsAbs(config.CertExportDir)) {
		_, _ = fmt.Fprintln(stderr, "broker requires an absolute credential root, Doppler token file, or TCP mTLS control")
		return 2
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

// The bootstrap workstation invokes this fixed exit-code-only readiness probe
// inside the reconciler as its configured non-root UID/GID.
func runBrokerReady(args []string, stderr io.Writer) int {
	flags := flag.NewFlagSet("broker ready", flag.ContinueOnError)
	flags.SetOutput(stderr)
	var control tcpControlFlags
	control.registerClient(flags)
	dir := flags.String("control-dir", "", "absolute broker control directory")
	rawEpoch := flags.String("epoch", "", "expected policy epoch")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	epoch, err := uuid.Parse(*rawEpoch)
	if err != nil || epoch == uuid.Nil || flags.NArg() != 0 {
		return 2
	}
	useTCP := control.anySet()
	if useTCP && *dir != "" {
		_, _ = fmt.Fprintln(stderr, "broker ready cannot mix TCP mTLS and Unix control directory flags")
		return 2
	}
	var client *brokercontrol.Client
	if useTCP {
		client, err = control.client()
		if err != nil {
			_, _ = fmt.Fprintln(stderr, err)
			return 2
		}
	} else {
		if !filepath.IsAbs(*dir) {
			return 2
		}
		client, err = brokercontrol.NewClient(filepath.Join(*dir, brokercontrol.SocketName))
		if err != nil {
			return 1
		}
	}
	defer client.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	status, err := client.GetStatus(ctx)
	if err != nil {
		return 1
	}
	if useTCP {
		if _, _, err := brokercontrol.ScopedCurrent(status, client.Scope(), epoch, time.Now(), 20*time.Second); err != nil {
			return 1
		}
		return 0
	}
	if _, _, err := brokercontrol.Current(status, epoch, time.Now(), 20*time.Second); err != nil {
		return 1
	}
	return 0
}
