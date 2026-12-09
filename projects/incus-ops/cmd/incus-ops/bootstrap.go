package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"

	"github.com/sphr2k/charmcli/operation"
	"github.com/sphr2k/charmcli/output"
	"github.com/sphr2k/charmcli/render"
	"github.com/sphr2k/charmcli/ui"

	"github.com/sphr2k/incus-ops/internal/bootstrap"
	"github.com/sphr2k/incus-ops/internal/gitsource"
	"github.com/sphr2k/incus-ops/internal/policy"
)

func runBootstrap(args []string, stdout, stderr io.Writer) int {
	return runBootstrapOperation("", args, stdout, stderr)
}

func runBootstrapOperation(verb string, args []string, stdout, stderr io.Writer) int {
	var config gitsource.Config
	cfg := bootstrap.Options{BrokerTokens: make(map[string]string)}
	flags := flag.NewFlagSet("incus-ops bootstrap", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.StringVar(&config.URL, "url", "", "HTTPS Git repository URL")
	flags.StringVar(&config.Ref, "ref", "", "Full Git ref or SHA-1 commit ID")
	flags.StringVar(&config.Path, "path", ".", "Manifest root relative to the repository")
	flags.StringVar(&config.TokenFile, "token-file", "", "Absolute path to the read-only Git token")
	flags.StringVar(&config.CAFile, "ca-file", "", "Absolute path to the Git server CA bundle")
	apply := flags.Bool("apply", verb == "apply", "Stage and start management roles, then hand off to the reconciler")
	var format string
	if verb != "" {
		flags.StringVar(&format, "output", "human", "Output format: human or json")
		flags.StringVar(&format, "o", "human", "Output format: human or json")
	}
	if verb == "apply" {
		flags.StringVar(&cfg.ReviewedPlan, "plan-digest", "", "Digest from the reviewed bootstrap plan")
	}
	rpc := flags.Bool("broker-control-rpc", true, "Deprecated compatibility flag; bootstrap always uses the broker control socket")
	flags.StringVar(&cfg.Revision, "revision", "", "Exact verified Git revision authorized for bootstrap")
	flags.StringVar(&cfg.StateDir, "state-dir", "", "Persistent private local bootstrap checkpoint directory")
	flags.StringVar(&cfg.Endpoint, "endpoint", "", "Incus HTTPS origin reachable by both workstation and reconciler")
	flags.StringVar(&cfg.ServerCert, "server-cert", "", "Pinned Incus server certificate file")
	flags.StringVar(&cfg.ClientCert, "client-cert", "", "Trusted Incus operator certificate file")
	flags.StringVar(&cfg.ClientKey, "client-key", "", "Private Incus operator key file")
	flags.StringVar(&cfg.Network, "network", "", "Existing network fallback for roles without networkRef")
	flags.StringVar(&cfg.ACMECA, "acme-ca", "", "Optional ACME directory URL override for CertMagic (defaults to Let's Encrypt)")
	flags.StringVar(&cfg.ACMEEmail, "acme-email", "", "Optional ACME account contact email for CertMagic")
	flags.Func("broker-token-file", "Doppler provider name and private token file as provider=/path (repeatable)", func(value string) error {
		provider, file, ok := strings.Cut(value, "=")
		if !ok || provider == "" || file == "" || cfg.BrokerTokens[provider] != "" {
			return errors.New("expected a unique provider and file")
		}
		cfg.BrokerTokens[provider] = file
		return nil
	})
	flags.Func("approve-pool-adoption", "Approve the exact reported pool adoption digest (repeatable)", func(value string) error {
		if !policy.ValidDigest(value) {
			return errors.New("expected the reported pool adoption digest")
		}
		cfg.PoolApprovals = append(cfg.PoolApprovals, value)
		return nil
	})
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if flags.NArg() != 0 || config.URL == "" || config.Ref == "" {
		_, _ = fmt.Fprintln(stderr, "bootstrap requires a Git URL and ref")
		return 2
	}
	if !*rpc {
		_, _ = fmt.Fprintln(stderr, "file-based broker bootstrap has been removed")
		return 2
	}
	cfg.Git = config
	if verb != "" {
		if *apply != (verb == "apply") || (format != "human" && format != "json") {
			_, _ = fmt.Fprintln(stderr, "invalid bootstrap operation or output format")
			return 2
		}
		if *apply && (!policy.ValidDigest(cfg.ReviewedPlan) || cfg.Revision == "") {
			_, _ = fmt.Fprintln(stderr, "apply bootstrap requires -revision and -plan-digest from the reviewed plan")
			return 2
		}
		cfg.Progress = func(step string) { _, _ = fmt.Fprintln(stderr, step) }
	} else if *apply {
		if err := cfg.Validate(); err != nil {
			_, _ = fmt.Fprintln(stderr, err)
			return 2
		}
	} else if cfg.StateDir != "" || cfg.Endpoint != "" || cfg.ServerCert != "" || cfg.ClientCert != "" ||
		cfg.ClientKey != "" || cfg.Network != "" || len(cfg.BrokerTokens) != 0 || len(cfg.PoolApprovals) != 0 {
		_, _ = fmt.Fprintln(stderr, "Incus deployment inputs require -apply")
		return 2
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	source, err := gitsource.New(ctx, config)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	defer func() { _ = source.Close() }()
	result, err := source.Poll(ctx)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	desired, err := result.Snapshot.Manifests()
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	plan, err := desired.PlanBootstrap(config.TokenFile != "")
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	if cfg.Revision != "" && cfg.Revision != result.Snapshot.Revision {
		_, _ = fmt.Fprintln(stderr, "the Git snapshot does not match the authorized bootstrap revision")
		return 1
	}
	if verb == "plan" {
		cfg.Revision = result.Snapshot.Revision
		cfg.Preview = func(review bootstrap.LivePlan) error {
			return writeBootstrapPlan(stdout, format, review)
		}
	}
	if *apply || cfg.Preview != nil {
		var reviewed bootstrap.LivePlan
		if verb == "apply" {
			cfg.OnReviewed = func(plan bootstrap.LivePlan) { reviewed = plan }
		}
		if err := bootstrap.Apply(ctx, cfg, source, result, desired, plan); err != nil {
			_, _ = fmt.Fprintln(stderr, err)
			return 1
		}
		if cfg.Preview != nil {
			return 0
		}
		if format == "json" {
			result := bootstrap.ApplyResult{Revision: result.Snapshot.Revision, Project: desired.Project.Metadata.Name,
				Status: "handed-off", Plan: reviewed}
			if err := output.Write(stdout, output.JSON, result, output.Renderers[bootstrap.ApplyResult]{}); err != nil {
				_, _ = fmt.Fprintln(stderr, err)
				return 1
			}
			return 0
		}
		_, _ = fmt.Fprintf(stdout, "Handed off bootstrap revision %s in project %s after broker policy acknowledgment\n",
			result.Snapshot.Revision, desired.Project.Metadata.Name)
		return 0
	}
	_, _ = fmt.Fprintf(stdout, "Validated bootstrap plan for revision %s with project %s, reconciler %s, broker %s and required pools %s\n",
		result.Snapshot.Revision, desired.Project.Metadata.Name, plan.Reconciler.Metadata.Name, plan.Broker.Metadata.Name, strings.Join(plan.Pools, ", "))
	for _, network := range plan.Networks {
		_, _ = fmt.Fprintf(stdout, "Required network %s (%s in %s)\n", network.Metadata.Name, network.Spec.Type, network.Spec.Project)
	}
	if plan.Reconciler.Spec.NetworkRef == nil || plan.Broker.Spec.NetworkRef == nil {
		_, _ = fmt.Fprintln(stdout, "A management role requires an existing network supplied with -network")
	}
	return 0
}

func writeBootstrapPlan(w io.Writer, format string, review bootstrap.LivePlan) error {
	return output.Write(w, output.Format(format), review, output.Renderers[bootstrap.LivePlan]{Human: renderBootstrapPlan})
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
			row.Details = append(row.Details, "-approve-pool-adoption "+change.Approval)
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
