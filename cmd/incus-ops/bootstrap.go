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

	"github.com/sphr2k/incus-ops/internal/gitsource"
)

func runBootstrap(args []string, stdout, stderr io.Writer) int {
	var config gitsource.Config
	flags := flag.NewFlagSet("incus-ops bootstrap", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.StringVar(&config.URL, "url", "", "HTTPS Git repository URL")
	flags.StringVar(&config.Ref, "ref", "", "Full Git ref or SHA-1 commit ID")
	flags.StringVar(&config.Path, "path", ".", "Manifest root relative to the repository")
	flags.StringVar(&config.TokenFile, "token-file", "", "Absolute path to the read-only Git token")
	flags.StringVar(&config.CAFile, "ca-file", "", "Absolute path to the Git server CA bundle")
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
	_, _ = fmt.Fprintf(stdout, "Validated bootstrap plan for revision %s with project %s, reconciler %s, broker %s and required pools %s\n",
		result.Snapshot.Revision, desired.Project.Metadata.Name, plan.Reconciler.Metadata.Name, plan.Broker.Metadata.Name, strings.Join(plan.Pools, ", "))
	return 0
}
