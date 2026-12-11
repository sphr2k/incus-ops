package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"
	"github.com/sphr2k/charmcli"
	"github.com/sphr2k/charmcli/operation"
	"github.com/sphr2k/charmcli/output"
	"github.com/sphr2k/charmcli/render"
	"github.com/sphr2k/charmcli/ui"

	"github.com/sphr2k/incus-ops/internal/bootstrap"
	"github.com/sphr2k/incus-ops/internal/gitsource"
	"github.com/sphr2k/incus-ops/internal/policy"
)

type bootstrapFlags struct {
	git          gitsource.Config
	opts         bootstrap.Options
	brokerTokens []string
	approvals    []string
}

func (f *bootstrapFlags) addCommonFlags(cmd *cobra.Command) {
	cmd.Flags().StringVar(&f.git.URL, "url", "", "HTTPS Git repository URL")
	cmd.Flags().StringVar(&f.git.Ref, "ref", "", "Full Git ref or SHA-1 commit ID")
	cmd.Flags().StringVar(&f.git.Path, "path", ".", "Manifest root relative to the repository")
	cmd.Flags().StringVar(&f.git.TokenFile, "token-file", "", "Absolute path to the read-only Git token")
	cmd.Flags().StringVar(&f.git.CAFile, "ca-file", "", "Absolute path to the Git server CA bundle")
	cmd.Flags().StringVar(&f.opts.Revision, "revision", "", "Exact verified Git revision authorized for bootstrap")
	cmd.Flags().StringVar(&f.opts.StateDir, "state-dir", "", "Persistent private local bootstrap checkpoint directory")
	cmd.Flags().StringVar(&f.opts.Endpoint, "endpoint", "", "Incus HTTPS origin reachable by both workstation and reconciler")
	cmd.Flags().StringVar(&f.opts.ClusterMember, "cluster-member", "", "Scope the deployment to this cluster member; --endpoint may be any member of its cluster")
	cmd.Flags().StringVar(&f.opts.ServerCert, "server-cert", "", "Pinned Incus server certificate file")
	cmd.Flags().StringVar(&f.opts.ClientCert, "client-cert", "", "Trusted Incus operator certificate file")
	cmd.Flags().StringVar(&f.opts.ClientKey, "client-key", "", "Private Incus operator key file")
	cmd.Flags().StringVar(&f.opts.Network, "network", "", "Existing network fallback for roles without networkRef")
	cmd.Flags().StringVar(&f.opts.ACMECA, "acme-ca", "", "Optional ACME directory URL override for CertMagic (defaults to Let's Encrypt)")
	cmd.Flags().StringVar(&f.opts.ACMEEmail, "acme-email", "", "Optional ACME account contact email for CertMagic")
	cmd.Flags().StringArrayVar(&f.brokerTokens, "broker-token-file", nil, "Doppler provider name and private token file as provider=/path (repeatable)")
	cmd.Flags().StringArrayVar(&f.approvals, "approve-pool-adoption", nil, "Approve the exact reported pool adoption digest (repeatable)")
}

func (f *bootstrapFlags) resolve() (bootstrap.Options, error) {
	if f.git.URL == "" || f.git.Ref == "" {
		return bootstrap.Options{}, errors.New("bootstrap requires --url and --ref")
	}
	cfg := f.opts
	cfg.Git = f.git
	cfg.BrokerTokens = make(map[string]string, len(f.brokerTokens))
	for _, value := range f.brokerTokens {
		provider, file, ok := strings.Cut(value, "=")
		if !ok || provider == "" || file == "" || cfg.BrokerTokens[provider] != "" {
			return bootstrap.Options{}, fmt.Errorf("invalid --broker-token-file %q: expected a unique provider=/path", value)
		}
		cfg.BrokerTokens[provider] = file
	}
	for _, value := range f.approvals {
		if !policy.ValidDigest(value) {
			return bootstrap.Options{}, fmt.Errorf("invalid --approve-pool-adoption %q: expected sha256:<hex>", value)
		}
		cfg.PoolApprovals = append(cfg.PoolApprovals, value)
	}
	return cfg, nil
}

func newPlanBootstrapCommand(state *cliState) *cobra.Command {
	var bf bootstrapFlags
	selector := output.NewSelector(output.Human, output.Human, output.JSON, output.YAML)

	cmd := &cobra.Command{
		Use:   "bootstrap",
		Short: "Compare a verified Git snapshot with the live Incus server",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			format, err := selector.Format()
			if err != nil {
				return charmcli.Usage(err)
			}
			cfg, err := bf.resolve()
			if err != nil {
				return charmcli.Usage(err)
			}
			cfg.Progress = func(step string) { _, _ = fmt.Fprintln(cmd.ErrOrStderr(), step) }

			ctx, cancel := state.commandContext(cmd.Context(), 0)
			defer cancel()

			source, err := gitsource.New(ctx, cfg.Git)
			if err != nil {
				return charmcli.Failure(err)
			}
			defer func() { _ = source.Close() }()

			result, err := source.Poll(ctx)
			if err != nil {
				return classifyBootstrapError(err)
			}
			desired, err := result.Snapshot.Manifests()
			if err != nil {
				_, _ = fmt.Fprintln(cmd.ErrOrStderr(), err)
				return charmcli.Exit(1)
			}
			plan, err := desired.PlanBootstrap(cfg.Git.TokenFile != "")
			if err != nil {
				_, _ = fmt.Fprintln(cmd.ErrOrStderr(), err)
				return charmcli.Exit(1)
			}
			if cfg.Revision != "" && cfg.Revision != result.Snapshot.Revision {
				_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "the Git snapshot does not match the authorized bootstrap revision")
				return charmcli.Exit(1)
			}
			cfg.Revision = result.Snapshot.Revision
			cfg.Preview = func(review bootstrap.LivePlan) error {
				return writeBootstrapPlan(cmd.OutOrStdout(), format, review)
			}
			if err := bootstrap.Apply(ctx, cfg, source, result, desired, plan); err != nil {
				return classifyBootstrapError(err)
			}
			return nil
		},
	}

	bf.addCommonFlags(cmd)
	selector.AddFlags(cmd)
	return cmd
}

func newApplyBootstrapCommand(state *cliState) *cobra.Command {
	var (
		bf  bootstrapFlags
		yes bool
	)
	selector := output.NewSelector(output.Human, output.Human, output.JSON, output.YAML)

	cmd := &cobra.Command{
		Use:   "bootstrap",
		Short: "Apply a reviewed bootstrap plan",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			format, err := selector.Format()
			if err != nil {
				return charmcli.Usage(err)
			}
			cfg, err := bf.resolve()
			if err != nil {
				return charmcli.Usage(err)
			}
			if !policy.ValidDigest(cfg.ReviewedPlan) || cfg.Revision == "" {
				return charmcli.Usage(errors.New("apply bootstrap requires --revision and --plan-digest from the reviewed plan"))
			}

			ctx, cancel := state.commandContext(cmd.Context(), 0)
			defer cancel()

			source, err := gitsource.New(ctx, cfg.Git)
			if err != nil {
				return charmcli.Failure(err)
			}
			defer func() { _ = source.Close() }()

			result, err := source.Poll(ctx)
			if err != nil {
				return classifyBootstrapError(err)
			}
			desired, err := result.Snapshot.Manifests()
			if err != nil {
				_, _ = fmt.Fprintln(cmd.ErrOrStderr(), err)
				return charmcli.Exit(1)
			}
			plan, err := desired.PlanBootstrap(cfg.Git.TokenFile != "")
			if err != nil {
				_, _ = fmt.Fprintln(cmd.ErrOrStderr(), err)
				return charmcli.Exit(1)
			}
			if cfg.Revision != result.Snapshot.Revision {
				_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "the Git snapshot does not match the authorized bootstrap revision")
				return charmcli.Exit(1)
			}

			if err := ui.ConfirmExact(ctx, state.runtime, ui.ConfirmExactOptions{
				Title:       fmt.Sprintf("Apply bootstrap plan to project %s?", desired.Project.Metadata.Name),
				Description: fmt.Sprintf("Endpoint %s · revision %s · plan %s", cfg.Endpoint, result.Snapshot.Revision, cfg.ReviewedPlan),
				Expected:    desired.Project.Metadata.Name,
				Placeholder: desired.Project.Metadata.Name,
				Bypass:      yes,
			}); err != nil {
				if errors.Is(err, ui.ErrNonInteractive) {
					return charmcli.Usage(errors.New("apply bootstrap requires --yes in non-interactive mode"))
				}
				return err
			}

			var reviewed bootstrap.LivePlan
			cfg.OnReviewed = func(live bootstrap.LivePlan) { reviewed = live }
			cfg.Progress = func(step string) { _, _ = fmt.Fprintln(cmd.ErrOrStderr(), step) }

			applyErr := ui.Activity(ctx, state.runtime, "Applying bootstrap plan", func(actCtx context.Context) error {
				return bootstrap.Apply(actCtx, cfg, source, result, desired, plan)
			})
			if applyErr != nil {
				return classifyBootstrapError(applyErr)
			}

			res := bootstrap.ApplyResult{
				Revision: result.Snapshot.Revision,
				Project:  desired.Project.Metadata.Name,
				Status:   "handed-off",
				Plan:     reviewed,
			}
			return output.Write(cmd.OutOrStdout(), format, res, output.Renderers[bootstrap.ApplyResult]{
				Human: func(w io.Writer, r bootstrap.ApplyResult) error {
					styler := render.New(w)
					ui.PrintStatusLine(w, styler, ui.StatusLine{
						Level: ui.EventSuccess,
						Label: fmt.Sprintf("Handed off bootstrap revision %s in project %s after broker policy acknowledgment", r.Revision, r.Project),
					})
					return nil
				},
			})
		},
	}

	bf.addCommonFlags(cmd)
	cmd.Flags().StringVar(&bf.opts.ReviewedPlan, "plan-digest", "", "Digest from the reviewed bootstrap plan")
	cmd.Flags().BoolVar(&yes, "yes", false, "Bypass interactive confirmation")
	selector.AddFlags(cmd)
	return cmd
}

func classifyBootstrapError(err error) error {
	if errors.Is(err, context.Canceled) {
		return err
	}
	return charmcli.Failure(err)
}

func writeBootstrapPlan(w io.Writer, format output.Format, review bootstrap.LivePlan) error {
	return output.Write(w, format, review, output.Renderers[bootstrap.LivePlan]{Human: renderBootstrapPlan})
}

func renderBootstrapPlan(w io.Writer, review bootstrap.LivePlan) error {
	presentation := operation.Plan{}
	for _, change := range review.Resources {
		row := operation.Change{Resource: change.Kind + " " + change.Scope + "/" + change.Name, Action: change.Action}
		if change.Blocker != "" {
			row.Details = append(row.Details, change.Blocker)
		}
		for _, field := range change.Fields {
			row.Details = append(row.Details, fmt.Sprintf("%s: %q → %q", field.Field, field.Before, field.After))
		}
		if change.Approval != "" {
			row.Details = append(row.Details, "--approve-pool-adoption "+change.Approval)
		}
		presentation.Changes = append(presentation.Changes, row)
	}
	styler := render.New(w)
	operation.PrintPlan(w, styler, presentation, operation.RenderOptions{
		Title: "Bootstrap plan",
		Context: []ui.Field{
			{Label: "target", Value: review.Endpoint},
			{Label: "server pin", Value: review.ServerPin},
			{Label: "revision", Value: review.Revision},
			{Label: "plan digest", Value: review.Digest},
		},
	})
	for _, destination := range review.Credentials {
		ui.PrintStatusLine(w, styler, ui.StatusLine{Level: ui.EventInfo, Label: "credential input ready", Value: destination})
	}
	return nil
}
