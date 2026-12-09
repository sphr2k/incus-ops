package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"

	"github.com/sphr2k/incus-ops/internal/gitsource"
)

func validateGit(args []string, stdout, stderr io.Writer) int {
	var config gitsource.Config
	flags := flag.NewFlagSet("validate-git", flag.ContinueOnError)
	flags.SetOutput(stderr)
	registerClusterMembers(flags, &config.ClusterMembers)
	flags.StringVar(&config.URL, "url", "", "HTTPS repository URL without credentials")
	flags.StringVar(&config.Ref, "ref", "", "full branch or tag ref, or SHA-1 commit ID")
	flags.StringVar(&config.Path, "path", ".", "manifest directory relative to the repository root")
	flags.StringVar(&config.Project, "project", "", "default project for manifests that omit metadata.project")
	flags.StringVar(&config.TokenFile, "token-file", "", "absolute path to a read-only HTTPS token file")
	flags.StringVar(&config.CAFile, "ca-file", "", "absolute path to a PEM CA bundle for the Git server")
	flags.StringVar(&config.AcceptedRevision, "accepted-revision", "", "previously accepted SHA-1 commit ID for history verification")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if flags.NArg() != 0 || config.URL == "" || config.Ref == "" {
		_, _ = fmt.Fprintln(stderr, "expected -url and -ref without positional arguments")
		flags.Usage()
		return 2
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	source, err := gitsource.New(ctx, config)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	result, pollErr := source.Poll(ctx)
	closeErr := source.Close()
	for _, err := range []error{pollErr, closeErr} {
		if err != nil {
			_, _ = fmt.Fprintln(stderr, err)
			return 1
		}
	}
	_, _ = fmt.Fprintf(stdout, "Validated Git revision %s\n", result.Snapshot.Revision)
	return 0
}
