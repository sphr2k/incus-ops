package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/spf13/cobra"
	"github.com/sphr2k/charmcli"
	"github.com/sphr2k/charmcli/operation"
	"github.com/sphr2k/charmcli/output"
	"github.com/sphr2k/charmcli/render"
	"github.com/sphr2k/charmcli/ui"

	"github.com/sphr2k/incus-ops/internal/enrollment"
)

type apiAccessFlags struct {
	opts enrollment.Options
}

func (f *apiAccessFlags) addFlags(cmd *cobra.Command) {
	cmd.Flags().StringVar(&f.opts.SSHHost, "ssh-host", "", "Kairos SSH host or IP")
	cmd.Flags().StringVar(&f.opts.SSHUser, "ssh-user", "kairos", "Kairos user with authorized non-interactive sudo")
	cmd.Flags().IntVar(&f.opts.SSHPort, "ssh-port", 22, "Kairos SSH port")
	cmd.Flags().StringVar(&f.opts.SSHKey, "ssh-key", "", "Optional absolute SSH identity file")
	cmd.Flags().StringVar(&f.opts.KnownHosts, "known-hosts", "", "Absolute known_hosts file containing the verified Kairos host key")
	cmd.Flags().StringVar(&f.opts.Endpoint, "endpoint", "", "Incus HTTPS origin")
	cmd.Flags().StringVar(&f.opts.Listener, "listen", "", "Private Incus listener IP and port")
	cmd.Flags().StringVar(&f.opts.ClientCert, "client-cert", "", "Public TLS operator certificate file")
	cmd.Flags().StringVar(&f.opts.ClientKey, "client-key", "", "Private TLS operator key used locally for HTTPS verification")
	cmd.Flags().StringVar(&f.opts.ServerPin, "server-cert", "", "Local server certificate pin to create or verify")
	cmd.Flags().StringVar(&f.opts.Name, "name", "incus-ops-operator", "Operator certificate name in Incus")
}

type apiAccessResult struct {
	Status   string            `json:"status" yaml:"status"`
	Endpoint string            `json:"endpoint" yaml:"endpoint"`
	SSHHost  string            `json:"sshHost" yaml:"sshHost"`
	Plan     enrollment.Review `json:"plan" yaml:"plan"`
}

func newPlanAPIAccessCommand(state *cliState) *cobra.Command {
	var af apiAccessFlags
	selector := output.NewSelector(output.Human, output.Human, output.JSON, output.YAML)

	cmd := &cobra.Command{
		Use:   "api-access",
		Short: "Preview initial Incus HTTPS listener, trust, and pin setup over Rig SSH",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			format, err := selector.Format()
			if err != nil {
				return charmcli.Usage(err)
			}
			if err := af.opts.Validate(); err != nil {
				return charmcli.Usage(err)
			}
			ctx, cancel := state.commandContext(cmd.Context(), time.Minute)
			defer cancel()

			review, err := enrollment.Plan(ctx, af.opts)
			if err != nil {
				if errors.Is(err, context.Canceled) {
					return err
				}
				return charmcli.Failure(err)
			}
			if err := writeAPIAccessPlan(cmd.OutOrStdout(), format, review); err != nil {
				return charmcli.Failure(err)
			}
			if review.Blocked {
				return charmcli.Exit(1)
			}
			return nil
		},
	}

	af.addFlags(cmd)
	selector.AddFlags(cmd)
	return cmd
}

func newApplyAPIAccessCommand(state *cliState) *cobra.Command {
	var (
		af  apiAccessFlags
		yes bool
	)
	selector := output.NewSelector(output.Human, output.Human, output.JSON, output.YAML)

	cmd := &cobra.Command{
		Use:   "api-access",
		Short: "Establish pinned Incus HTTPS access on a Kairos host over Rig SSH",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			format, err := selector.Format()
			if err != nil {
				return charmcli.Usage(err)
			}
			if err := af.opts.Validate(); err != nil {
				return charmcli.Usage(err)
			}
			ctx, cancel := state.commandContext(cmd.Context(), time.Minute)
			defer cancel()

			review, err := enrollment.Plan(ctx, af.opts)
			if err != nil {
				if errors.Is(err, context.Canceled) {
					return err
				}
				return charmcli.Failure(err)
			}
			if review.Blocked {
				_ = writeAPIAccessPlan(cmd.ErrOrStderr(), output.Human, review)
				return charmcli.Exit(1)
			}

			hasChanges := false
			for _, ch := range review.Changes {
				if ch.Action != "unchanged" {
					hasChanges = true
					break
				}
			}
			if hasChanges {
				if err := ui.ConfirmExact(ctx, state.runtime, ui.ConfirmExactOptions{
					Title:       fmt.Sprintf("Establish Incus HTTPS API access on %s?", af.opts.SSHHost),
					Description: fmt.Sprintf("Listener %s · endpoint %s · cert %s", af.opts.Listener, af.opts.Endpoint, af.opts.Name),
					Expected:    af.opts.SSHHost,
					Placeholder: af.opts.SSHHost,
					Bypass:      yes,
				}); err != nil {
					if errors.Is(err, ui.ErrNonInteractive) {
						return charmcli.Usage(errors.New("apply api-access requires --yes in non-interactive mode"))
					}
					return err
				}
			}

			runErr := ui.Activity(ctx, state.runtime, "Configuring Incus HTTPS API access", func(actCtx context.Context) error {
				return enrollment.Run(actCtx, af.opts)
			})
			if runErr != nil {
				if errors.Is(runErr, context.Canceled) {
					return runErr
				}
				return charmcli.Failure(runErr)
			}

			res := apiAccessResult{
				Status:   "verified",
				Endpoint: af.opts.Endpoint,
				SSHHost:  af.opts.SSHHost,
				Plan:     review,
			}
			return output.Write(cmd.OutOrStdout(), format, res, output.Renderers[apiAccessResult]{
				Human: func(w io.Writer, r apiAccessResult) error {
					styler := render.New(w)
					ui.PrintStatusLine(w, styler, ui.StatusLine{
						Level: ui.EventSuccess,
						Label: "Verified pinned Incus HTTPS access for the operator",
						Value: r.Endpoint,
					})
					return nil
				},
			})
		},
	}

	af.addFlags(cmd)
	cmd.Flags().BoolVar(&yes, "yes", false, "Bypass interactive confirmation")
	selector.AddFlags(cmd)
	return cmd
}

func writeAPIAccessPlan(w io.Writer, format output.Format, review enrollment.Review) error {
	return output.Write(w, format, review, output.Renderers[enrollment.Review]{Human: renderAPIAccessPlan})
}

func renderAPIAccessPlan(w io.Writer, review enrollment.Review) error {
	presentation := operation.Plan{}
	for _, change := range review.Changes {
		row := operation.Change{
			Resource: change.Resource,
			Action:   change.Action,
			Details:  append([]string{}, change.Details...),
		}
		if change.Blocker != "" {
			row.Details = append(row.Details, change.Blocker)
		}
		presentation.Changes = append(presentation.Changes, row)
	}
	styler := render.New(w)
	operation.PrintPlan(w, styler, presentation, operation.RenderOptions{
		Title: "Incus API access plan",
		Context: []ui.Field{
			{Label: "ssh host", Value: review.SSHHost},
			{Label: "endpoint", Value: review.Endpoint},
			{Label: "listener", Value: review.Listener},
			{Label: "server pin", Value: review.ServerPin},
		},
	})
	return nil
}
