package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"syscall"
	"time"

	"charm.land/fang/v2"
	"github.com/spf13/cobra"
	"github.com/sphr2k/charmcli"

	"github.com/sphr2k/incus-ops/internal/buildinfo"
)

var (
	version        = "dev"
	sourceRevision = ""
)

type cliState struct {
	runtime        *charmcli.Runtime
	nonInteractive bool
	timeout        time.Duration
}

func (s *cliState) commandContext(parent context.Context, fallback time.Duration) (context.Context, context.CancelFunc) {
	d := s.timeout
	if d <= 0 {
		d = fallback
	}
	if d <= 0 {
		return context.WithCancel(parent)
	}
	return context.WithTimeout(parent, d)
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(runWithStreams(ctx, os.Args[1:], charmcli.DefaultStreams()))
}

func run(args []string, stdout, stderr io.Writer) int {
	streams := charmcli.Streams{In: strings.NewReader(""), Out: stdout, Err: stderr}
	return runWithStreams(context.Background(), args, streams, charmcli.WithCapabilities(charmcli.Capabilities{}))
}

func runWithStreams(ctx context.Context, args []string, streams charmcli.Streams, rtOpts ...charmcli.RuntimeOption) int {
	if args == nil {
		args = []string{}
	}
	if len(args) == 1 && (args[0] == "--version" || args[0] == "-v" || args[0] == "--build-info") {
		flag := args[0]
		if flag == "-v" {
			flag = "--version"
		}
		if buildinfo.Write(flag, streams.Out, "incus-ops", version, sourceRevision) {
			return 0
		}
	}

	app := charmcli.New(
		charmcli.WithBuildInfo(charmcli.BuildInfo{Version: version, Commit: sourceRevision}),
		charmcli.WithRuntimeOptions(rtOpts...),
		charmcli.WithFangOptions(
			fang.WithErrorHandler(func(w io.Writer, _ fang.Styles, err error) {
				if err != nil {
					_, _ = fmt.Fprintln(w, err.Error())
				}
			}),
		),
		charmcli.WithErrorTransform(redactError),
	)

	return app.Run(ctx, args, streams, func(rt *charmcli.Runtime) *cobra.Command {
		state := &cliState{runtime: rt}
		return newRootCommand(state)
	})
}

func newRootCommand(state *cliState) *cobra.Command {
	var showBuildInfo bool
	root := &cobra.Command{
		Use:   "incus-ops",
		Short: "Validate, inspect, and bootstrap declarative Incus GitOps deployments.",
		Example: strings.TrimSpace(`
incus-ops validate ./resources
incus-ops remote add lab https://incus-ops.example.org --auth-type oidc
incus-ops status --expect-revision <sha> --expect-digest <sha256>
incus-ops get instances
incus-ops describe instance caddy
incus-ops diff
incus-ops journal --history
incus-ops events -f
incus-ops sync --wait
incus-ops plan bootstrap --url <repo> --ref refs/heads/main
incus-ops plan api-access --ssh-host <host> --known-hosts <file> --endpoint <url> --listen <addr>
`),
		SilenceUsage:  true,
		SilenceErrors: true,
		PersistentPreRunE: func(_ *cobra.Command, _ []string) error {
			if state.nonInteractive {
				state.runtime.Capabilities.Interactive = false
			}
			if state.timeout < 0 {
				return charmcli.Usage(errors.New("--timeout must not be negative"))
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			if showBuildInfo {
				buildinfo.Write("--build-info", cmd.OutOrStdout(), "incus-ops", version, sourceRevision)
				return nil
			}
			return cmd.Help()
		},
	}

	root.Flags().BoolVar(&showBuildInfo, "build-info", false, "Show JSON build identity")
	root.PersistentFlags().BoolVar(&state.nonInteractive, "non-interactive", false, "Disable interactive prompts and terminal UI")
	root.PersistentFlags().DurationVar(&state.timeout, "timeout", 0, "Overall command timeout (default varies by command)")

	root.AddCommand(
		newApplyCommand(state),
		newDescribeCommand(state),
		newDiffCommand(state),
		newEventsCommand(state),
		newGetCommand(state),
		newJournalCommand(state),
		newObserveCommand(state),
		newPlanCommand(state),
		newRemoteCommand(state),
		newRenderCommand(state),
		newStatusCommand(state),
		newSyncCommand(state),
		newValidateCommand(state),
	)
	return root
}

func newPlanCommand(state *cliState) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "plan",
		Short: "Preview bootstrap, API access, or lifecycle changes without mutation",
	}
	cmd.AddCommand(
		newPlanAPIAccessCommand(state),
		newPlanBootstrapCommand(state),
		newPlanLifecycleCommand(state),
	)
	return cmd
}

func newApplyCommand(state *cliState) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "apply",
		Short: "Converge reviewed bootstrap or initial API access state",
	}
	cmd.AddCommand(
		newApplyAPIAccessCommand(state),
		newApplyBootstrapCommand(state),
	)
	return cmd
}

var pemBlockPattern = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]+-----.*?-----END [A-Z0-9 ]+-----`)

func redactError(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	if pemBlockPattern.MatchString(msg) {
		msg = pemBlockPattern.ReplaceAllString(msg, "[REDACTED PEM]")
		return errors.New(msg)
	}
	return err
}
