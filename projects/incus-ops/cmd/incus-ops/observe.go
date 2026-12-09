package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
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
	"github.com/sphr2k/incus-ops/internal/observer"
)

func newObserveCommand(state *cliState) *cobra.Command {
	var (
		cfg        incusapi.Config
		options    observer.Options
		serverCert string
		clientCert string
		clientKey  string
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
				members, listErr := client.ListClusterMembers(ctx)
				client.Close()
				if listErr != nil || len(members) == 0 {
					return charmcli.Usage(errors.New("clustered Incus server requires --member <name>"))
				}
				sort.Slice(members, func(i, j int) bool {
					return members[i].ServerName < members[j].ServerName
				})
				names := make([]string, 0, len(members))
				opts := make([]ui.Option[string], 0, len(members))
				for _, m := range members {
					names = append(names, m.ServerName)
					label := m.ServerName
					if m.Status != "" {
						label += " (" + m.Status + ")"
					}
					opts = append(opts, ui.Option[string]{Label: label, Value: m.ServerName})
				}
				if !state.runtime.Capabilities.Interactive {
					return charmcli.Usage(fmt.Errorf("clustered Incus server requires --member <name> (available: %s)", strings.Join(names, ", ")))
				}
				chosen, selErr := ui.Select(ctx, state.runtime, ui.SelectOptions[string]{
					Title:       "Select cluster member to observe",
					Description: "This Incus server is clustered; choose one member to stream.",
					Options:     opts,
					Filtering:   len(opts) > 5,
				})
				if selErr != nil {
					return selErr
				}
				cfg.ClusterMember = chosen
				client, err = incusapi.Connect(ctx, cfg)
				if err != nil {
					return charmcli.Failure(fmt.Errorf("could not establish authenticated Incus connection to member %q: %w", chosen, err))
				}
			}
			defer client.Close()

			controller, err := observer.New(client, options)
			if err != nil {
				return charmcli.Failure(err)
			}
			if err := reportCoverage(ctx, controller, cmd.OutOrStdout(), format); err != nil {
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
	return cmd
}

func reportCoverage(ctx context.Context, observerController *observer.Controller, out io.Writer, format output.Format) error {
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
