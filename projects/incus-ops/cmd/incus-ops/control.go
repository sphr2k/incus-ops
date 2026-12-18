package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/spf13/cobra"
	"github.com/sphr2k/charmcli"
	"github.com/sphr2k/charmcli/output"
	"github.com/sphr2k/charmcli/ui"

	"github.com/sphr2k/incus-ops/internal/controlapi"
	controlv1 "github.com/sphr2k/incus-ops/internal/controlapi/wire/v1"
	"github.com/sphr2k/incus-ops/internal/controlapi/wire/v1/controlv1connect"
	"github.com/sphr2k/incus-ops/internal/deploymentstatus"
)

// controlFlags select the control API and the caller's credential. The TLS
// file flags are shared with the legacy readback flags where both exist.
type controlFlags struct {
	remote        string
	url           string
	pin           string
	githubActions bool
	audience      string
	tokenFile     string
	serverCert    *string
	clientCert    *string
	clientKey     *string
}

func (c *controlFlags) addFlags(cmd *cobra.Command) {
	cmd.Flags().StringVar(&c.remote, "remote", "", "Control API remote (default: the configured default remote)")
	cmd.Flags().StringVar(&c.url, "control-url", "", "Control API HTTPS origin, without a stored remote")
	cmd.Flags().StringVar(&c.pin, "server-pin", "", "Control API server public key pin (sha256:<hex>)")
	cmd.Flags().BoolVar(&c.githubActions, "oidc-github-actions", false, "Authenticate with the GitHub Actions workflow identity")
	cmd.Flags().StringVar(&c.audience, "oidc-audience", "", "Audience of the GitHub Actions identity token")
	cmd.Flags().StringVar(&c.tokenFile, "token-file", "", "File with a bearer JWT (or set "+tokenEnv+")")
	if c.serverCert == nil {
		c.serverCert, c.clientCert, c.clientKey = new(string), new(string), new(string)
		cmd.Flags().StringVar(c.serverCert, "server-cert", "", "Control API server certificate to pin")
		cmd.Flags().StringVar(c.clientCert, "client-cert", "", "TLS client certificate for mTLS")
		cmd.Flags().StringVar(c.clientKey, "client-key", "", "TLS client private key for mTLS")
	}
}

// explicit reports whether the caller selected the control API by flag.
func (c *controlFlags) explicit() bool {
	return c.remote != "" || c.url != "" || c.githubActions
}

// configured reports whether a default remote exists.
func (c *controlFlags) configured() bool {
	config, _, err := loadRemotes()
	return err == nil && config.DefaultRemote != ""
}

func readPin(certFile string) (string, error) {
	data, err := os.ReadFile(certFile)
	if err != nil {
		return "", err
	}
	block, _ := pem.Decode(data)
	if block == nil || block.Type != "CERTIFICATE" {
		return "", errors.New("server certificate file holds no certificate")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return "", err
	}
	return controlapi.PublicKeyPin(cert), nil
}

func loadClientCertificate(certFile, keyFile string) (*tls.Certificate, error) {
	if certFile == "" && keyFile == "" {
		return nil, nil
	}
	if certFile == "" || keyFile == "" {
		return nil, errors.New("mTLS needs both --client-cert and --client-key")
	}
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, errors.New("could not load the TLS client certificate")
	}
	return &cert, nil
}

func (c *controlFlags) bearerOverride() (controlapi.TokenSource, error) {
	switch {
	case c.githubActions:
		if c.audience == "" {
			return nil, charmcli.Usage(errors.New("--oidc-github-actions requires --oidc-audience"))
		}
		return githubActionsToken(c.audience), nil
	case c.tokenFile != "":
		data, err := os.ReadFile(c.tokenFile)
		if err != nil {
			return nil, err
		}
		return staticToken(strings.TrimSpace(string(data))), nil
	case os.Getenv(tokenEnv) != "":
		return staticToken(strings.TrimSpace(os.Getenv(tokenEnv))), nil
	}
	return nil, nil
}

// options resolves the effective client options from flags and the store.
func (c *controlFlags) options() (controlapi.ClientOptions, error) {
	override, err := c.bearerOverride()
	if err != nil {
		return controlapi.ClientOptions{}, err
	}
	pin := c.pin
	if pin == "" && *c.serverCert != "" {
		if pin, err = readPin(*c.serverCert); err != nil {
			return controlapi.ClientOptions{}, fmt.Errorf("could not read --server-cert: %w", err)
		}
	}
	certificate, err := loadClientCertificate(*c.clientCert, *c.clientKey)
	if err != nil {
		return controlapi.ClientOptions{}, err
	}
	if c.url != "" {
		if c.remote != "" {
			return controlapi.ClientOptions{}, charmcli.Usage(errors.New("cannot combine --control-url with --remote"))
		}
		if override == nil && certificate == nil {
			return controlapi.ClientOptions{}, charmcli.Usage(errors.New("--control-url needs a credential: --client-cert/--client-key, --oidc-github-actions, --token-file or " + tokenEnv))
		}
		return controlapi.ClientOptions{URL: c.url, Pin: pin, Certificate: certificate, Token: override}, nil
	}
	config, dir, err := loadRemotes()
	if err != nil {
		return controlapi.ClientOptions{}, err
	}
	name := c.remote
	if name == "" {
		name = config.DefaultRemote
	}
	entry, ok := config.Remotes[name]
	if name == "" || !ok {
		return controlapi.ClientOptions{}, charmcli.Usage(errors.New("no control API remote; run incus-ops remote add, or pass --control-url"))
	}
	options := controlapi.ClientOptions{URL: entry.URL, Pin: entry.ServerPin, Certificate: certificate, Token: override}
	if pin != "" {
		options.Pin = pin
	}
	if options.Certificate == nil && options.Token == nil {
		switch entry.AuthType {
		case authTypeTLS:
			if options.Certificate, err = loadClientCertificate(entry.ClientCert, entry.ClientKey); err != nil {
				return controlapi.ClientOptions{}, err
			}
		case authTypeOIDC:
			if entry.OIDC == nil {
				return controlapi.ClientOptions{}, fmt.Errorf("remote %q has no OIDC settings; run incus-ops remote login %s", name, name)
			}
			options.Token = oidcTokenSource(dir, name, *entry.OIDC)
		}
	}
	return options, nil
}

func (c *controlFlags) client() (controlv1connect.ControlServiceClient, error) {
	options, err := c.options()
	if err != nil {
		return nil, err
	}
	return controlapi.NewClient(options)
}

// apiError turns RPC errors into short operator messages.
func apiError(err error) error {
	var rpc *connect.Error
	if errors.As(err, &rpc) {
		switch rpc.Code() {
		case connect.CodeUnauthenticated:
			return errors.New("control API rejected the credential (unauthenticated)")
		case connect.CodePermissionDenied:
			return errors.New("control API denied the request: " + rpc.Message())
		default:
			return fmt.Errorf("control API: %s: %s", rpc.Code(), rpc.Message())
		}
	}
	return fmt.Errorf("control API is unreachable: %w", err)
}

func decodeDocument(data []byte) (deploymentstatus.Deployment, error) {
	report, err := deploymentstatus.Decode(bytes.NewReader(data))
	if err != nil {
		return deploymentstatus.Deployment{}, fmt.Errorf("control API returned an invalid status document: %w", err)
	}
	return report, nil
}

func deprecated(cmd *cobra.Command, what string) {
	_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Deprecated: %s reads the legacy status.json file API, which will be removed; use the control API (incus-ops remote add, or --control-url).\n", what)
}

func newRemoteCommand(state *cliState) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "remote",
		Short: "Manage control API remotes",
	}
	cmd.AddCommand(newRemoteAddCommand(state), newRemoteListCommand(), newRemoteSwitchCommand(), newRemoteRemoveCommand(), newRemoteLoginCommand(state))
	return cmd
}

func newRemoteAddCommand(state *cliState) *cobra.Command {
	var (
		authType, pin, serverCert, clientCert, clientKey string
		issuer, clientID, audience                       string
		accept                                           bool
	)
	cmd := &cobra.Command{
		Use:   "add <name> <url>",
		Short: "Add a control API remote and pin its server key",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			if !remoteName.MatchString(name) {
				return charmcli.Usage(fmt.Errorf("invalid remote name %q", name))
			}
			origin, err := controlapi.ParseOrigin(args[1])
			if err != nil {
				return charmcli.Usage(err)
			}
			if authType != authTypeTLS && authType != authTypeOIDC {
				return charmcli.Usage(errors.New("--auth-type must be tls or oidc"))
			}
			ctx, cancel := state.commandContext(cmd.Context(), 10*time.Minute)
			defer cancel()
			if pin == "" && serverCert != "" {
				if pin, err = readPin(serverCert); err != nil {
					return charmcli.Usage(err)
				}
			}
			if pin != "" {
				normalized, ok := controlapi.NormalizePin(pin)
				if !ok {
					return charmcli.Usage(errors.New("--server-pin must be sha256:<64 hex>"))
				}
				pin = normalized
			} else {
				cert, err := controlapi.FetchServerCertificate(ctx, origin)
				if err != nil {
					return charmcli.Failure(fmt.Errorf("could not reach %s: %w", origin, err))
				}
				pin = controlapi.PublicKeyPin(cert)
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Server key pin: sha256:%s\n", pin)
				ok, err := ui.Confirm(ctx, state.runtime, ui.ConfirmOptions{Title: "Trust this server key?", Bypass: accept})
				if err != nil {
					return charmcli.Usage(errors.New("confirm the server key interactively, or pass --server-pin or --accept-certificate"))
				}
				if !ok {
					return charmcli.Exit(1)
				}
			}
			entry := remoteEntry{URL: origin, AuthType: authType, ServerPin: pin}
			config, dir, err := loadRemotes()
			if err != nil {
				return charmcli.Failure(err)
			}
			switch authType {
			case authTypeTLS:
				if clientCert == "" || clientKey == "" {
					return charmcli.Usage(errors.New("--auth-type tls requires --client-cert and --client-key"))
				}
				if _, err := loadClientCertificate(clientCert, clientKey); err != nil {
					return charmcli.Usage(err)
				}
				if entry.ClientCert, err = absolute(clientCert); err != nil {
					return charmcli.Failure(err)
				}
				if entry.ClientKey, err = absolute(clientKey); err != nil {
					return charmcli.Failure(err)
				}
			case authTypeOIDC:
				settings := oidcSettings{Issuer: issuer, ClientID: clientID, Audience: audience}
				if settings.Issuer == "" || settings.ClientID == "" {
					login, err := controlapi.DiscoverDeviceLogin(ctx, controlapi.ClientOptions{URL: origin, Pin: pin})
					if err != nil {
						return charmcli.Failure(fmt.Errorf("%w; pass --oidc-issuer and --oidc-client-id", err))
					}
					settings = oidcSettings{Issuer: login.Issuer, ClientID: login.ClientID, Audience: login.Audience}
				}
				entry.OIDC = &settings
				if _, err := deviceLogin(ctx, cmd.ErrOrStderr(), dir, name, settings); err != nil {
					return charmcli.Failure(err)
				}
			}
			config.Remotes[name] = entry
			if config.DefaultRemote == "" {
				config.DefaultRemote = name
			}
			if err := saveRemotes(config, dir); err != nil {
				return charmcli.Failure(err)
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Remote %s added.\n", name)
			return nil
		},
	}
	cmd.Flags().StringVar(&authType, "auth-type", authTypeOIDC, "Authentication: oidc or tls")
	cmd.Flags().StringVar(&pin, "server-pin", "", "Expected server public key pin (sha256:<hex>)")
	cmd.Flags().StringVar(&serverCert, "server-cert", "", "Server certificate file to pin")
	cmd.Flags().BoolVar(&accept, "accept-certificate", false, "Trust the presented server key without a prompt")
	cmd.Flags().StringVar(&clientCert, "client-cert", "", "TLS client certificate (auth-type tls)")
	cmd.Flags().StringVar(&clientKey, "client-key", "", "TLS client private key (auth-type tls)")
	cmd.Flags().StringVar(&issuer, "oidc-issuer", "", "OIDC issuer (default: advertised by the server)")
	cmd.Flags().StringVar(&clientID, "oidc-client-id", "", "OIDC device login client (default: advertised by the server)")
	cmd.Flags().StringVar(&audience, "oidc-audience", "", "Expected token audience (informational)")
	return cmd
}

func absolute(path string) (string, error) {
	if strings.HasPrefix(path, "/") {
		return path, nil
	}
	wd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	return wd + "/" + path, nil
}

func newRemoteLoginCommand(state *cliState) *cobra.Command {
	return &cobra.Command{
		Use:   "login [name]",
		Short: "Sign in to an OIDC remote with the device authorization grant",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			config, dir, err := loadRemotes()
			if err != nil {
				return charmcli.Failure(err)
			}
			name := config.DefaultRemote
			if len(args) == 1 {
				name = args[0]
			}
			entry, ok := config.Remotes[name]
			if !ok || entry.AuthType != authTypeOIDC || entry.OIDC == nil {
				return charmcli.Usage(fmt.Errorf("remote %q is not an OIDC remote", name))
			}
			ctx, cancel := state.commandContext(cmd.Context(), 10*time.Minute)
			defer cancel()
			if _, err := deviceLogin(ctx, cmd.ErrOrStderr(), dir, name, *entry.OIDC); err != nil {
				return charmcli.Failure(err)
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Signed in to %s.\n", name)
			return nil
		},
	}
}

func newRemoteListCommand() *cobra.Command {
	selector := output.NewSelector(output.Human, output.Human, output.JSON, output.YAML)
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List control API remotes",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			format, err := selector.Format()
			if err != nil {
				return charmcli.Usage(err)
			}
			config, _, err := loadRemotes()
			if err != nil {
				return charmcli.Failure(err)
			}
			return output.Write(cmd.OutOrStdout(), format, config, output.Renderers[remoteConfig]{
				Human: func(w io.Writer, c remoteConfig) error {
					for _, name := range sortedRemotes(c) {
						entry := c.Remotes[name]
						marker := " "
						if name == c.DefaultRemote {
							marker = "*"
						}
						if _, err := fmt.Fprintf(w, "%s %-16s %-5s %s\n", marker, name, entry.AuthType, entry.URL); err != nil {
							return err
						}
					}
					return nil
				},
			})
		},
	}
	selector.AddFlags(cmd)
	return cmd
}

func newRemoteSwitchCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "switch <name>",
		Short: "Make a remote the default",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			config, dir, err := loadRemotes()
			if err != nil {
				return charmcli.Failure(err)
			}
			if _, ok := config.Remotes[args[0]]; !ok {
				return charmcli.Usage(fmt.Errorf("unknown remote %q", args[0]))
			}
			config.DefaultRemote = args[0]
			return saveRemotes(config, dir)
		},
	}
}

func newRemoteRemoveCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "remove <name>",
		Short: "Remove a remote and its cached tokens",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			config, dir, err := loadRemotes()
			if err != nil {
				return charmcli.Failure(err)
			}
			if _, ok := config.Remotes[args[0]]; !ok {
				return charmcli.Usage(fmt.Errorf("unknown remote %q", args[0]))
			}
			delete(config.Remotes, args[0])
			if config.DefaultRemote == args[0] {
				config.DefaultRemote = ""
			}
			_ = os.Remove(tokenPath(dir, args[0]))
			return saveRemotes(config, dir)
		},
	}
}

func shortRevision(revision string) string {
	if len(revision) > 12 {
		return revision[:12]
	}
	return dashIfEmpty(revision)
}

func usageOrFailure(err error) error {
	var coded charmcli.ExitCoder
	if errors.As(err, &coded) {
		return err
	}
	return charmcli.Failure(err)
}

func newEventsCommand(state *cliState) *cobra.Command {
	var (
		cf     controlFlags
		tail   uint32
		follow bool
	)
	cmd := &cobra.Command{
		Use:   "events",
		Short: "Stream sanitized reconcile events (JSON lines)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			client, err := cf.client()
			if err != nil {
				return usageOrFailure(err)
			}
			ctx, cancel := state.commandContext(cmd.Context(), 0)
			defer cancel()
			stream, err := client.WatchEvents(ctx, &controlv1.WatchEventsRequest{Tail: tail, NoFollow: !follow})
			if err != nil {
				return charmcli.Failure(apiError(err))
			}
			defer func() { _ = stream.Close() }()
			for {
				event, err := stream.Receive()
				if err != nil {
					if errors.Is(err, io.EOF) || ctx.Err() != nil {
						return nil
					}
					return charmcli.Failure(apiError(err))
				}
				if event.GetDropped() > 0 {
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "(%d events dropped)\n", event.GetDropped())
				}
				line := map[string]json.RawMessage{
					"time":  json.RawMessage(fmt.Sprintf("%q", time.Unix(0, event.GetTimeUnixNano()).UTC().Format(time.RFC3339Nano))),
					"event": event.GetEventJson(),
				}
				data, err := json.Marshal(line)
				if err != nil {
					return charmcli.Failure(err)
				}
				if _, err := fmt.Fprintln(cmd.OutOrStdout(), string(data)); err != nil {
					return err
				}
			}
		},
	}
	cf.addFlags(cmd)
	cmd.Flags().Uint32Var(&tail, "tail", 20, "Replay this many buffered events first")
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "Follow new events")
	return cmd
}

type syncBlocker struct {
	Resource   string `json:"resource" yaml:"resource"`
	Member     string `json:"member,omitempty" yaml:"member,omitempty"`
	Reason     string `json:"reason" yaml:"reason"`
	Detail     string `json:"detail,omitempty" yaml:"detail,omitempty"`
	Actionable bool   `json:"actionable,omitempty" yaml:"actionable,omitempty"`
	NextStep   string `json:"nextStep,omitempty" yaml:"nextStep,omitempty"`
}

type syncPayload struct {
	RunID             uint64                      `json:"runId" yaml:"runId"`
	Coalesced         bool                        `json:"coalesced" yaml:"coalesced"`
	Completed         bool                        `json:"completed" yaml:"completed"`
	SourceFresh       bool                        `json:"sourceFresh" yaml:"sourceFresh"`
	ActiveRevision    string                      `json:"activeRevision,omitempty" yaml:"activeRevision,omitempty"`
	CandidateRevision string                      `json:"candidateRevision,omitempty" yaml:"candidateRevision,omitempty"`
	Reason            string                      `json:"reason,omitempty" yaml:"reason,omitempty"`
	Convergence       *deploymentstatus.Condition `json:"convergence,omitempty" yaml:"convergence,omitempty"`
	Blockers          []syncBlocker               `json:"blockers,omitempty" yaml:"blockers,omitempty"`
}

func newSyncCommand(state *cliState) *cobra.Command {
	var (
		cf   controlFlags
		wait bool
	)
	selector := output.NewSelector(output.Human, output.Human, output.JSON, output.YAML)
	cmd := &cobra.Command{
		Use:   "sync",
		Short: "Trigger an immediate Git source poll and reconcile pass (admin)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			format, err := selector.Format()
			if err != nil {
				return charmcli.Usage(err)
			}
			client, err := cf.client()
			if err != nil {
				return usageOrFailure(err)
			}
			ctx, cancel := state.commandContext(cmd.Context(), 5*time.Minute)
			defer cancel()
			started := time.Now()
			resp, err := client.TriggerReconcile(ctx, &controlv1.TriggerReconcileRequest{Wait: wait})
			if err != nil {
				return charmcli.Failure(apiError(err))
			}
			payload := syncPayload{RunID: resp.GetRunId(), Coalesced: resp.GetCoalesced(), Completed: resp.GetCompleted(),
				SourceFresh: resp.GetSourceFresh(), ActiveRevision: resp.GetActiveRevision(),
				CandidateRevision: resp.GetCandidateRevision(), Reason: resp.GetReason()}
			converged := true
			if wait {
				var progress io.Writer
				if format == output.Human {
					progress = cmd.ErrOrStderr()
				}
				condition, blockers := awaitConvergence(ctx, client, resp.GetActiveRevision(), started, progress)
				payload.Convergence = &condition
				payload.Blockers = blockers
				converged = resp.GetSourceFresh() && condition.State == deploymentstatus.Healthy
			}
			if err := output.Write(cmd.OutOrStdout(), format, payload, output.Renderers[syncPayload]{
				Human: func(w io.Writer, p syncPayload) error {
					_, _ = fmt.Fprintf(w, "Run %d", p.RunID)
					if p.Coalesced {
						_, _ = fmt.Fprint(w, " (joined a pending poll)")
					}
					_, _ = fmt.Fprintln(w)
					if p.Completed {
						_, _ = fmt.Fprintf(w, "Source: fresh=%t active=%s candidate=%s %s\n", p.SourceFresh,
							shortRevision(p.ActiveRevision), shortRevision(p.CandidateRevision), p.Reason)
					}
					if p.Convergence != nil {
						_, err := fmt.Fprintf(w, "Convergence: %s (%s)\n", p.Convergence.State, p.Convergence.Reason)
						if err != nil {
							return err
						}
					}
					for _, b := range p.Blockers {
						kindLabel := "transient"
						if b.Actionable {
							kindLabel = "actionable"
						}
						name := b.Resource
						if b.Member != "" {
							name += " (" + b.Member + ")"
						}
						line := fmt.Sprintf("  - %s [%s]: %s", name, kindLabel, b.Reason)
						if b.Detail != "" {
							line += " — " + b.Detail
						}
						_, _ = fmt.Fprintln(w, line)
						if b.NextStep != "" {
							_, _ = fmt.Fprintf(w, "    next: %s\n", b.NextStep)
						}
					}
					return nil
				},
			}); err != nil {
				return charmcli.Failure(err)
			}
			if !converged {
				return charmcli.Exit(1)
			}
			return nil
		},
	}
	cf.addFlags(cmd)
	selector.AddFlags(cmd)
	cmd.Flags().BoolVar(&wait, "wait", false, "Wait for the poll and for the applied revision to converge")
	return cmd
}

// awaitConvergence polls status until a document sampled after the trigger
// shows the revision applied and healthy, or ctx ends.
func awaitConvergence(ctx context.Context, client controlv1connect.ControlServiceClient, revision string, after time.Time, progress io.Writer) (deploymentstatus.Condition, []syncBlocker) {
	last := deploymentstatus.Condition{State: deploymentstatus.Unknown, Reason: "status_unavailable"}
	var lastBlockers []syncBlocker
	lastSig := ""
	for {
		resp, err := client.GetStatus(ctx, &controlv1.GetStatusRequest{})
		if err == nil {
			if report, err := decodeDocument(resp.GetDeploymentJson()); err == nil {
				last = report.Summarize(time.Now())
				lastBlockers = extractSyncBlockers(report)
				if report.PublishedAt.After(after) && report.ActiveRevision == revision &&
					report.AppliedRevision == revision && last.State == deploymentstatus.Healthy {
					return last, nil
				}
				if progress != nil {
					sig := formatBlockerSignature(last, lastBlockers)
					if sig != "" && sig != lastSig {
						lastSig = sig
						_, _ = fmt.Fprintln(progress, sig)
					}
				}
			}
		}
		select {
		case <-ctx.Done():
			if last.State == deploymentstatus.Healthy {
				last = deploymentstatus.Condition{State: deploymentstatus.Pending, Reason: "revision_not_applied"}
			}
			return last, lastBlockers
		case <-time.After(3 * time.Second):
		}
	}
}

func extractSyncBlockers(report deploymentstatus.Deployment) []syncBlocker {
	var out []syncBlocker
	for _, res := range report.Resources {
		if strings.EqualFold(res.Reconciliation.State, deploymentstatus.Verified) ||
			strings.EqualFold(res.Reconciliation.State, deploymentstatus.NotApplicable) {
			continue
		}
		out = append(out, syncBlocker{
			Resource:   res.Kind + "/" + res.Name,
			Member:     res.Member,
			Reason:     res.Reconciliation.Reason,
			Detail:     res.Detail,
			Actionable: res.Actionable,
			NextStep:   res.NextStep,
		})
	}
	return out
}

func formatBlockerSignature(cond deploymentstatus.Condition, blockers []syncBlocker) string {
	if len(blockers) == 0 {
		if cond.Reason == "" {
			return ""
		}
		return fmt.Sprintf("Waiting: %s (%s)", cond.State, cond.Reason)
	}
	parts := make([]string, 0, len(blockers))
	for _, b := range blockers {
		kindLabel := "transient"
		if b.Actionable {
			kindLabel = "actionable"
		}
		part := fmt.Sprintf("%s [%s: %s]", b.Resource, kindLabel, b.Reason)
		if b.Detail != "" {
			part += " (" + b.Detail + ")"
		}
		parts = append(parts, part)
	}
	return "Waiting: " + strings.Join(parts, "; ")
}
