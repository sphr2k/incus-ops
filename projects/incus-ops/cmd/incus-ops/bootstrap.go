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

	"github.com/sphr2k/incus-ops/internal/bootstrap"
	"github.com/sphr2k/incus-ops/internal/gitsource"
	"github.com/sphr2k/incus-ops/internal/policy"
)

func runBootstrap(args []string, stdout, stderr io.Writer) int {
	var config gitsource.Config
	cfg := bootstrap.Options{BrokerTokens: make(map[string]string)}
	flags := flag.NewFlagSet("incus-ops bootstrap", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.StringVar(&config.URL, "url", "", "HTTPS Git repository URL")
	flags.StringVar(&config.Ref, "ref", "", "Full Git ref or SHA-1 commit ID")
	flags.StringVar(&config.Path, "path", ".", "Manifest root relative to the repository")
	flags.StringVar(&config.TokenFile, "token-file", "", "Absolute path to the read-only Git token")
	flags.StringVar(&config.CAFile, "ca-file", "", "Absolute path to the Git server CA bundle")
	apply := flags.Bool("apply", false, "Stage and start management roles, then hand off to the reconciler")
	rpc := flags.Bool("broker-control-rpc", true, "Deprecated compatibility flag; bootstrap always uses the broker control socket")
	flags.StringVar(&cfg.Revision, "revision", "", "Exact verified Git revision authorized for bootstrap")
	flags.StringVar(&cfg.StateDir, "state-dir", "", "Persistent private local bootstrap checkpoint directory")
	flags.StringVar(&cfg.Endpoint, "endpoint", "", "Incus HTTPS origin reachable by both workstation and reconciler")
	flags.StringVar(&cfg.ServerCert, "server-cert", "", "Pinned Incus server certificate file")
	flags.StringVar(&cfg.ClientCert, "client-cert", "", "Trusted Incus operator certificate file")
	flags.StringVar(&cfg.ClientKey, "client-key", "", "Private Incus operator key file")
	flags.StringVar(&cfg.Network, "network", "", "Existing network fallback for roles without networkRef")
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
	if *apply {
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
	if *apply {
		if err := bootstrap.Apply(ctx, cfg, source, result, desired, plan); err != nil {
			_, _ = fmt.Fprintln(stderr, err)
			return 1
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
