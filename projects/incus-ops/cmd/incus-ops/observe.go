package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	cosi "github.com/cosi-project/runtime/pkg/controller/runtime"
	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"go.uber.org/zap"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/observer"
)

func observeIncus(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("incus-ops reconcile observe", flag.ContinueOnError)
	flags.SetOutput(stderr)
	var cfg incusapi.Config
	var options observer.Options
	flags.StringVar(&cfg.Endpoint, "endpoint", "", "Incus HTTPS origin")
	flags.StringVar(&cfg.Project, "project", "", "Incus project")
	serverCert := flags.String("server-cert", "", "Pinned server certificate file")
	clientCert := flags.String("client-cert", "", "Client certificate file")
	clientKey := flags.String("client-key", "", "Client private key file")
	flags.Func("pool", "Custom-volume pool (repeatable)", func(value string) error {
		options.Pools = append(options.Pools, value)
		return nil
	})
	flags.Usage = func() {
		_, _ = fmt.Fprintln(flags.Output(), "Usage: incus-ops reconcile observe [options]")
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if flags.NArg() != 0 || cfg.Endpoint == "" || cfg.Project == "" ||
		*serverCert == "" || *clientCert == "" || *clientKey == "" {
		_, _ = fmt.Fprintln(stderr, "reconcile observe: endpoint, project and three TLS files are required")
		return 2
	}
	for _, file := range []struct {
		path string
		pem  *string
	}{
		{*serverCert, &cfg.ServerCertPEM},
		{*clientCert, &cfg.ClientCertPEM},
		{*clientKey, &cfg.ClientKeyPEM},
	} {
		data, err := os.ReadFile(file.path)
		if err != nil {
			_, _ = fmt.Fprintln(stderr, "reconcile observe: could not read TLS files")
			return 1
		}
		*file.pem = strings.TrimSpace(string(data))
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	client, err := incusapi.Connect(ctx, cfg)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "reconcile observe: could not establish authenticated Incus connection")
		return 1
	}
	defer client.Close()
	controller, err := observer.New(client, options)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "reconcile observe: %v\n", err)
		return 1
	}
	if err := reportCoverage(ctx, controller, stdout); err != nil {
		_, _ = fmt.Fprintln(stderr, "reconcile observe: could not run observer")
		return 1
	}
	return 0
}

func reportCoverage(ctx context.Context, observerController *observer.Controller, output io.Writer) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	st := state.WrapCore(inmem.NewState())
	engine, err := cosi.NewRuntime(st, zap.NewNop())
	if err != nil {
		return err
	}
	if err := engine.RegisterController(observerController); err != nil {
		return err
	}
	events := make(chan state.Event)
	if err := st.WatchKind(ctx, resource.NewMetadata(observer.Namespace, observer.CoverageType, "", resource.VersionUndefined), events); err != nil {
		return err
	}
	finished := make(chan error, 1)
	go func() { finished <- engine.Run(ctx) }()

	encoder := json.NewEncoder(output)
	for {
		select {
		case err := <-finished:
			return err
		case event := <-events:
			if event.Type == state.Errored {
				cancel()
				return errors.Join(event.Error, <-finished)
			}
			if event.Type == state.Created || event.Type == state.Updated {
				if err := encoder.Encode(event.Resource.(*observer.Coverage).TypedSpec()); err != nil {
					cancel()
					return errors.Join(err, <-finished)
				}
			}
		}
	}
}
