package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	cosi "github.com/cosi-project/runtime/pkg/controller/runtime"
	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/spf13/cobra"
	"github.com/sphr2k/charmcli"
	"github.com/sphr2k/charmcli/output"
	"github.com/sphr2k/charmcli/render"
	"github.com/sphr2k/charmcli/ui"
	"go.uber.org/zap"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/logging"
	"github.com/sphr2k/incus-ops/internal/observer"
)

func newObserveCommand(state *cliState) *cobra.Command {
	var (
		cfg        incusapi.Config
		options    observer.Options
		serverCert string
		clientCert string
		clientKey  string
		logLevel   string
	)
	selector := output.NewSelector(output.Human, output.Human, output.JSON)

	cmd := &cobra.Command{
		Use:   "observe",
		Short: "Stream Incus inventory and live events",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			format, err := selector.Format()
			if err != nil {
				return charmcli.Usage(err)
			}
			level, err := logging.Level("--log-level", logLevel, os.Getenv)
			if err != nil {
				return charmcli.Usage(err)
			}
			var missing []string
			if cfg.Endpoint == "" {
				missing = append(missing, "--endpoint")
			}
			if cfg.Project == "" {
				missing = append(missing, "--project")
			}
			if serverCert == "" {
				missing = append(missing, "--server-cert")
			}
			if clientCert == "" {
				missing = append(missing, "--client-cert")
			}
			if clientKey == "" {
				missing = append(missing, "--client-key")
			}
			if len(missing) > 0 {
				return charmcli.Usage(fmt.Errorf("observe requires %s", strings.Join(missing, ", ")))
			}
			for _, item := range []struct {
				flagName string
				path     string
				pem      *string
			}{
				{"--server-cert", serverCert, &cfg.ServerCertPEM},
				{"--client-cert", clientCert, &cfg.ClientCertPEM},
				{"--client-key", clientKey, &cfg.ClientKeyPEM},
			} {
				data, readErr := os.ReadFile(item.path)
				if readErr != nil {
					return charmcli.Failure(fmt.Errorf("could not read %s (%s): %w", item.flagName, item.path, readErr))
				}
				*item.pem = strings.TrimSpace(string(data))
			}

			ctx, cancel := state.commandContext(cmd.Context(), 0)
			defer cancel()
			client, err := incusapi.Connect(ctx, cfg)
			if err != nil {
				return charmcli.Failure(fmt.Errorf("could not establish authenticated Incus connection: %w", err))
			}

			if client.Clustered() && !client.MemberScoped() {
				member := client.ServerName()
				client.Close()
				if member == "" {
					return charmcli.Usage(errors.New("clustered Incus server requires --member <name>"))
				}
				if !state.runtime.Capabilities.Interactive {
					return charmcli.Usage(fmt.Errorf("clustered Incus server requires --member %s (pinned endpoint belongs to %s)", member, member))
				}
				ok, confirmErr := ui.Confirm(ctx, state.runtime, ui.ConfirmOptions{
					Title:       fmt.Sprintf("Observe cluster member %q?", member),
					Description: fmt.Sprintf("Pinned endpoint %s belongs to member %s (other members require their own pinned endpoint).", cfg.Endpoint, member),
					Default:     true,
				})
				if confirmErr != nil {
					return confirmErr
				}
				if !ok {
					return context.Canceled
				}
				cfg.ClusterMember = member
				client, err = incusapi.Connect(ctx, cfg)
				if err != nil {
					return charmcli.Failure(fmt.Errorf("could not establish authenticated Incus connection to member %q: %w", member, err))
				}
			}
			defer client.Close()

			controller, err := observer.New(client, options)
			if err != nil {
				return charmcli.Failure(err)
			}
			logger := logging.New(cmd.ErrOrStderr(), level)
			defer func() { _ = logger.Sync() }()
			if err := reportCoverage(ctx, controller, logger, cmd.OutOrStdout(), format); err != nil {
				if errors.Is(err, context.Canceled) {
					return context.Canceled
				}
				return charmcli.Failure(fmt.Errorf("observer stopped with error: %w", err))
			}
			return nil
		},
	}

	selector.AddFlags(cmd)
	cmd.Flags().StringVar(&cfg.Endpoint, "endpoint", "", "Incus HTTPS origin")
	cmd.Flags().StringVar(&cfg.Project, "project", "", "Incus project")
	cmd.Flags().StringVar(&cfg.ClusterMember, "member", "", "Cluster member to observe (required on clustered servers)")
	cmd.Flags().StringVar(&serverCert, "server-cert", "", "Pinned server certificate file")
	cmd.Flags().StringVar(&clientCert, "client-cert", "", "Client certificate file")
	cmd.Flags().StringVar(&clientKey, "client-key", "", "Client private key file")
	cmd.Flags().StringArrayVar(&options.Pools, "pool", nil, "Custom-volume pool (repeatable)")
	cmd.Flags().StringVar(&logLevel, "log-level", "", logging.FlagUsage)
	return cmd
}

func reportCoverage(ctx context.Context, observerController *observer.Controller, logger *zap.Logger, out io.Writer, format output.Format) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	st := state.WrapCore(inmem.NewState())
	engine, err := cosi.NewRuntime(st, logger)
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

	encoder := json.NewEncoder(out)
	styler := render.New(out)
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
				spec := event.Resource.(*observer.Coverage).TypedSpec()
				if format == output.JSON {
					if err := encoder.Encode(spec); err != nil {
						cancel()
						return errors.Join(err, <-finished)
					}
					continue
				}
				raw, _ := json.Marshal(spec)
				ui.PrintStatusLine(out, styler, ui.StatusLine{
					Level: ui.EventInfo,
					Label: "coverage",
					Value: string(raw),
				})
			}
		}
	}
}
