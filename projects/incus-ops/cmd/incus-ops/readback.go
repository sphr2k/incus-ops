package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/sphr2k/charmcli"
	"github.com/sphr2k/charmcli/output"
	"github.com/sphr2k/charmcli/render"
	"github.com/sphr2k/charmcli/ui"

	controlv1 "github.com/sphr2k/incus-ops/internal/controlapi/wire/v1"
	"github.com/sphr2k/incus-ops/internal/deploymentstatus"
	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/management"
	"github.com/sphr2k/incus-ops/internal/policy"
)

var statusName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,62}$`)

type readbackFlags struct {
	endpoint   string
	project    string
	reconciler string
	serverCert string
	clientCert string
	clientKey  string
	statusFile string

	control controlFlags
	// api is set by validate when the command reads the control API.
	api bool
	// expectRevision and expectDigest request the server-side native check.
	expectRevision, expectDigest string
	// scope, when set, lists resources through ListResources.
	scope *deploymentstatus.Scope
	// resource, when set, reads one resource through GetResource.
	resource *[3]string
	// native is the server's native verification result.
	native *deploymentstatus.Condition
}

func (f *readbackFlags) addFlags(cmd *cobra.Command) {
	cmd.Flags().StringVar(&f.endpoint, "endpoint", "", "Incus HTTPS origin")
	cmd.Flags().StringVar(&f.project, "project", "", "Incus project")
	cmd.Flags().StringVar(&f.reconciler, "reconciler", "", "Deprecated: reconciler instance for operator File API retrieval")
	cmd.Flags().StringVar(&f.serverCert, "server-cert", "", "Pinned server certificate file (Incus, or the control API)")
	cmd.Flags().StringVar(&f.clientCert, "client-cert", "", "TLS client certificate file (Incus, or control API mTLS)")
	cmd.Flags().StringVar(&f.clientKey, "client-key", "", "TLS client private key file (Incus, or control API mTLS)")
	cmd.Flags().StringVar(&f.statusFile, "status-file", "", "Deprecated: status from a trusted read-only export")
	f.control.serverCert, f.control.clientCert, f.control.clientKey = &f.serverCert, &f.clientCert, &f.clientKey
	f.control.addFlags(cmd)
}

func (f *readbackFlags) validate(cmd *cobra.Command, strict bool) (bool, error) {
	legacy := f.statusFile != "" || f.reconciler != ""
	if legacy && f.control.explicit() {
		return false, errors.New("cannot combine the control API with --status-file or --reconciler")
	}
	if !legacy {
		if !f.control.explicit() && !f.control.configured() {
			return false, errors.New("select the control API with incus-ops remote add, --remote or --control-url (or the deprecated --status-file/--reconciler)")
		}
		if f.endpoint != "" || f.project != "" {
			return false, errors.New("--endpoint and --project apply only to the deprecated --status-file/--reconciler readback")
		}
		f.api = true
		return false, nil
	}
	deprecated(cmd, "--status-file/--reconciler")
	if f.statusFile != "" && f.reconciler != "" {
		return false, errors.New("cannot combine --status-file with --reconciler")
	}
	if f.reconciler != "" && !statusName.MatchString(f.reconciler) {
		return false, fmt.Errorf("invalid --reconciler name %q", f.reconciler)
	}
	needLive := strict || f.reconciler != "" || f.endpoint != "" || f.project != "" ||
		f.serverCert != "" || f.clientCert != "" || f.clientKey != ""
	if needLive {
		var missing []string
		if f.endpoint == "" {
			missing = append(missing, "--endpoint")
		}
		if f.project == "" {
			missing = append(missing, "--project")
		}
		if f.serverCert == "" {
			missing = append(missing, "--server-cert")
		}
		if f.clientCert == "" {
			missing = append(missing, "--client-cert")
		}
		if f.clientKey == "" {
			missing = append(missing, "--client-key")
		}
		if len(missing) > 0 {
			return false, fmt.Errorf("live readback requires %s", strings.Join(missing, ", "))
		}
	}
	return needLive, nil
}

func (f *readbackFlags) loadAPI(ctx context.Context) (deploymentstatus.Deployment, error) {
	client, err := f.control.client()
	if err != nil {
		return deploymentstatus.Deployment{}, err
	}
	var data []byte
	switch {
	case f.resource != nil:
		resp, err := client.GetResource(ctx, &controlv1.GetResourceRequest{Kind: f.resource[0], Name: f.resource[1], Pool: f.resource[2]})
		if err != nil {
			return deploymentstatus.Deployment{}, apiError(err)
		}
		data = resp.GetDeploymentJson()
	case f.scope != nil:
		resp, err := client.ListResources(ctx, &controlv1.ListResourcesRequest{IncludeRetained: f.scope.IncludeRetained, IncludeHistory: f.scope.IncludeHistory})
		if err != nil {
			return deploymentstatus.Deployment{}, apiError(err)
		}
		data = resp.GetDeploymentJson()
	default:
		resp, err := client.GetStatus(ctx, &controlv1.GetStatusRequest{ExpectRevision: f.expectRevision, ExpectDigest: f.expectDigest})
		if err != nil {
			return deploymentstatus.Deployment{}, apiError(err)
		}
		data = resp.GetDeploymentJson()
		if check := resp.GetNativeVerification(); check != nil {
			f.native = &deploymentstatus.Condition{State: check.GetState(), Reason: check.GetReason()}
		}
	}
	report, err := decodeDocument(data)
	if err != nil {
		return deploymentstatus.Deployment{}, err
	}
	return summarizeEvidence(report), nil
}

func (f *readbackFlags) load(ctx context.Context, needLive bool) (deploymentstatus.Deployment, *incusapi.Client, error) {
	if f.api {
		report, err := f.loadAPI(ctx)
		return report, nil, err
	}
	var client *incusapi.Client
	if needLive {
		cfg := incusapi.Config{Endpoint: f.endpoint, Project: f.project}
		for _, item := range []struct {
			flagName string
			path     string
			target   *string
		}{
			{"--server-cert", f.serverCert, &cfg.ServerCertPEM},
			{"--client-cert", f.clientCert, &cfg.ClientCertPEM},
			{"--client-key", f.clientKey, &cfg.ClientKeyPEM},
		} {
			data, err := os.ReadFile(item.path)
			if err != nil {
				return deploymentstatus.Deployment{}, nil, fmt.Errorf("could not read %s (%s): %w", item.flagName, item.path, err)
			}
			*item.target = string(data)
		}
		var err error
		client, err = incusapi.ConnectReadback(ctx, cfg)
		if err != nil {
			return deploymentstatus.Deployment{}, nil, fmt.Errorf("could not establish authenticated Incus connection: %w", err)
		}
		server, idErr := incusapi.ServerIdentity(cfg.ServerCertPEM)
		if idErr != nil {
			client.Close()
			return deploymentstatus.Deployment{}, nil, fmt.Errorf("invalid pinned server certificate: %w", idErr)
		}
		report, err := f.readReport(ctx, client)
		if err != nil {
			client.Close()
			return deploymentstatus.Deployment{}, nil, err
		}
		if report.ServerID != server || report.Project != cfg.Project {
			client.Close()
			return deploymentstatus.Deployment{}, nil, errors.New("deployment status belongs to a different server or project")
		}
		if f.reconciler != "" {
			for _, role := range report.Release.Roles {
				if role.Role == "reconciler" && role.Name != f.reconciler {
					client.Close()
					return deploymentstatus.Deployment{}, nil, errors.New("deployment status belongs to a different reconciler")
				}
			}
		}
		return summarizeEvidence(report), client, nil
	}

	report, err := f.readReport(ctx, nil)
	if err != nil {
		return deploymentstatus.Deployment{}, nil, err
	}
	return summarizeEvidence(report), nil, nil
}

func (f *readbackFlags) readReport(ctx context.Context, client *incusapi.Client) (deploymentstatus.Deployment, error) {
	if f.statusFile != "" {
		report, err := readStatusFile(f.statusFile)
		if err != nil {
			return deploymentstatus.Deployment{}, fmt.Errorf("could not read deployment status file %s: %w", f.statusFile, err)
		}
		return report, nil
	}
	report, err := client.ReadDeploymentStatus(ctx, f.reconciler)
	if err != nil {
		return deploymentstatus.Deployment{}, fmt.Errorf("could not read deployment status from reconciler %q: %w", f.reconciler, err)
	}
	return report, nil
}

func summarizeEvidence(report deploymentstatus.Deployment) deploymentstatus.Deployment {
	now := time.Now()
	overall := report.Summarize(now)
	report = report.WithCurrentCertificateEvidence(now)
	report.Overall = &overall
	if report.Stale(now) {
		report.Conditions = append(report.Conditions, deploymentstatus.Condition{State: deploymentstatus.Unknown, Reason: "status_stale"})
		for i := range report.Resources {
			report.Resources[i].Observed.State = "Stale"
			report.Resources[i].Reconciliation = deploymentstatus.Condition{State: deploymentstatus.Unknown, Reason: "status_stale"}
			report.Resources[i].Diff = deploymentstatus.Diff{State: "Stale", Reason: "status_stale"}
			// Stale delivery evidence says nothing about the workload now.
			report.Resources[i].Configuration = nil
			report.Resources[i].Certificate = nil
		}
	}
	return report
}

func newStatusCommand(state *cliState) *cobra.Command {
	var (
		rf               readbackFlags
		expectedRevision string
		expectedDigest   string
	)
	selector := output.NewSelector(output.Human, output.Human, output.JSON, output.YAML)

	cmd := &cobra.Command{
		Use:   "status",
		Short: "Report or verify deployment convergence",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			format, err := selector.Format()
			if err != nil {
				return charmcli.Usage(err)
			}
			strict := cmd.Flags().Changed("expect-revision") || cmd.Flags().Changed("expect-digest")
			if strict {
				if !deploymentstatus.ValidCommit(expectedRevision) {
					return charmcli.Usage(errors.New("--expect-revision requires a valid 40-character Git SHA-1 commit"))
				}
				if !deploymentstatus.ValidDigest(expectedDigest) {
					return charmcli.Usage(errors.New("--expect-digest requires a valid sha256:<hex> digest"))
				}
			}
			needLive, err := rf.validate(cmd, strict)
			if err != nil {
				return charmcli.Usage(err)
			}
			if strict {
				rf.expectRevision, rf.expectDigest = expectedRevision, expectedDigest
			}
			ctx, cancel := state.commandContext(cmd.Context(), 20*time.Second)
			defer cancel()
			report, client, err := rf.load(ctx, needLive)
			if err != nil {
				return charmcli.Failure(err)
			}
			if client != nil {
				defer client.Close()
			}
			if strict {
				check := report.Evaluate(time.Now(), expectedRevision, expectedDigest)
				if check.State == deploymentstatus.Verified {
					switch {
					case client != nil:
						check = management.VerifyNativeStatus(ctx, client, report, expectedRevision, expectedDigest)
					case rf.native != nil:
						// The reconciler checked its own native readback of
						// the roles; see the trust note in CONTROL-API.md.
						check = *rf.native
					case rf.api:
						check = deploymentstatus.Condition{State: deploymentstatus.Unknown, Reason: "live_inventory_unverified"}
					}
				}
				// The strict result replaces the weaker overall summary so
				// one report never carries two verdicts.
				report.Verification, report.Overall = &check, nil
			}
			if err := output.Write(cmd.OutOrStdout(), format, report, output.Renderers[deploymentstatus.Deployment]{
				Human: func(w io.Writer, d deploymentstatus.Deployment) error {
					return renderDeploymentStatus(w, d, state.runtime.Capabilities.Width)
				},
			}); err != nil {
				return charmcli.Failure(err)
			}
			if strict && report.Verification.State != deploymentstatus.Verified {
				return charmcli.Exit(1)
			}
			return nil
		},
	}

	rf.addFlags(cmd)
	selector.AddFlags(cmd)
	cmd.Flags().StringVar(&expectedRevision, "expect-revision", "", "Exact desired deployment Git commit")
	cmd.Flags().StringVar(&expectedDigest, "expect-digest", "", "Exact runtime OCI index or platform digest")
	return cmd
}

type kindSummary struct {
	Kind     string `json:"kind" yaml:"kind"`
	Total    int    `json:"total" yaml:"total"`
	Verified int    `json:"verified" yaml:"verified"`
	Pending  int    `json:"pending" yaml:"pending"`
	Other    int    `json:"other" yaml:"other"`
}

func summarizeKinds(resources []deploymentstatus.Resource) []kindSummary {
	byKind := make(map[string]*kindSummary)
	for _, res := range resources {
		entry := byKind[res.Kind]
		if entry == nil {
			entry = &kindSummary{Kind: res.Kind}
			byKind[res.Kind] = entry
		}
		entry.Total++
		switch strings.ToLower(string(res.Reconciliation.State)) {
		case "verified":
			entry.Verified++
		case "pending":
			entry.Pending++
		default:
			entry.Other++
		}
	}
	out := make([]kindSummary, 0, len(byKind))
	for _, entry := range byKind {
		out = append(out, *entry)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Kind < out[j].Kind })
	return out
}

func newGetCommand(state *cliState) *cobra.Command {
	var (
		rf    readbackFlags
		pool  string
		scope deploymentstatus.Scope
	)
	selector := output.NewSelector(output.Human, output.Human, output.JSON, output.YAML)

	cmd := &cobra.Command{
		Use:   "get [kind] [name]",
		Short: "List the current status quo: accepted resources and active blockers",
		Args:  cobra.RangeArgs(0, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			format, err := selector.Format()
			if err != nil {
				return charmcli.Usage(err)
			}
			needLive, err := rf.validate(cmd, false)
			if err != nil {
				return charmcli.Usage(err)
			}
			ctx, cancel := state.commandContext(cmd.Context(), 20*time.Second)
			defer cancel()
			rf.scope = &scope
			report, client, err := rf.load(ctx, needLive)
			if err != nil {
				return charmcli.Failure(err)
			}
			if client != nil {
				defer client.Close()
			}
			// The status quo hides settled history unless requested.
			report.Resources = scope.Filter(report.Resources)

			var kind, name string
			if len(args) == 0 {
				if pool != "" {
					return charmcli.Usage(errors.New("--pool requires StorageVolume kind"))
				}
				summaries := summarizeKinds(report.Resources)
				if state.runtime.Capabilities.Interactive && format == output.Human && len(summaries) > 0 {
					opts := []ui.Option[string]{{
						Label: fmt.Sprintf("All resources (%d)", len(report.Resources)),
						Value: "",
					}}
					for _, s := range summaries {
						opts = append(opts, ui.Option[string]{
							Label: fmt.Sprintf("%s (%d)", s.Kind, s.Total),
							Value: s.Kind,
						})
					}
					chosen, selErr := ui.Select(ctx, state.runtime, ui.SelectOptions[string]{
						Title:     "Select resource kind",
						Options:   opts,
						Filtering: len(opts) > 6,
					})
					if selErr != nil {
						return selErr
					}
					kind = chosen
				} else {
					type summaryPayload struct {
						SchemaVersion int           `json:"schemaVersion" yaml:"schemaVersion"`
						Revision      string        `json:"revision" yaml:"revision"`
						PublishedAt   time.Time     `json:"publishedAt" yaml:"publishedAt"`
						Kinds         []kindSummary `json:"kinds" yaml:"kinds"`
					}
					payload := summaryPayload{
						SchemaVersion: report.SchemaVersion,
						Revision:      report.ActiveRevision,
						PublishedAt:   report.PublishedAt,
						Kinds:         summaries,
					}
					return output.Write(cmd.OutOrStdout(), format, payload, output.Renderers[summaryPayload]{
						Human: func(w io.Writer, p summaryPayload) error {
							return renderKindSummaryTable(w, p.Kinds)
						},
					})
				}
			} else {
				var known bool
				kind, known, err = normalizeResourceKind(args[0])
				if err != nil {
					return charmcli.Usage(err)
				}
				if !known && !hasKindInReport(report.Resources, kind) {
					return charmcli.Usage(fmt.Errorf("unknown resource kind %q (available: %s)", args[0], strings.Join(availableKinds(report.Resources), ", ")))
				}
				if len(args) == 2 {
					if !statusName.MatchString(args[1]) {
						return charmcli.Usage(fmt.Errorf("invalid resource name %q", args[1]))
					}
					name = args[1]
				}
				if err := validatePoolFlag(kind, pool); err != nil {
					return charmcli.Usage(err)
				}
			}

			selected := selectResources(report.Resources, kind, name, pool)
			if name != "" && len(selected) == 0 {
				return charmcli.Failure(fmt.Errorf("%s %q not found", kind, name))
			}
			if name != "" && len(selected) > 1 {
				return charmcli.Usage(errors.New("resource selector is ambiguous; use --pool to select a StorageVolume"))
			}

			type getPayload struct {
				SchemaVersion int                         `json:"schemaVersion" yaml:"schemaVersion"`
				Revision      string                      `json:"revision" yaml:"revision"`
				PublishedAt   time.Time                   `json:"publishedAt" yaml:"publishedAt"`
				Resources     []deploymentstatus.Resource `json:"resources" yaml:"resources"`
			}
			payload := getPayload{
				SchemaVersion: report.SchemaVersion,
				Revision:      report.ActiveRevision,
				PublishedAt:   report.PublishedAt,
				Resources:     append([]deploymentstatus.Resource{}, selected...),
			}
			singleKind := kind != ""
			return output.Write(cmd.OutOrStdout(), format, payload, output.Renderers[getPayload]{
				Human: func(w io.Writer, p getPayload) error {
					return renderResourceTable(w, p.Resources, singleKind)
				},
			})
		},
	}

	rf.addFlags(cmd)
	selector.AddFlags(cmd)
	cmd.Flags().StringVar(&pool, "pool", "", "Select a StorageVolume in this pool")
	cmd.Flags().BoolVar(&scope.IncludeRetained, "include-retained", false, "Include out-of-Git resources the reconciler retains")
	cmd.Flags().BoolVar(&scope.IncludeHistory, "include-history", false, "Include settled history such as proven-absent orphans")
	return cmd
}

func newDescribeCommand(state *cliState) *cobra.Command {
	var (
		rf   readbackFlags
		pool string
	)
	selector := output.NewSelector(output.Human, output.Human, output.JSON, output.YAML)

	cmd := &cobra.Command{
		Use:   "describe [kind] [name]",
		Short: "Show detailed desired and observed resource state",
		Args:  cobra.RangeArgs(0, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			format, err := selector.Format()
			if err != nil {
				return charmcli.Usage(err)
			}
			needLive, err := rf.validate(cmd, false)
			if err != nil {
				return charmcli.Usage(err)
			}
			ctx, cancel := state.commandContext(cmd.Context(), 20*time.Second)
			defer cancel()
			if len(args) == 2 {
				if kind, known, kindErr := normalizeResourceKind(args[0]); kindErr == nil && known && statusName.MatchString(args[1]) {
					rf.resource = &[3]string{kind, args[1], pool}
				}
			}
			report, client, err := rf.load(ctx, needLive)
			if err != nil {
				return charmcli.Failure(err)
			}
			if client != nil {
				defer client.Close()
			}

			var kind, name string
			if len(args) >= 1 {
				var known bool
				kind, known, err = normalizeResourceKind(args[0])
				if err != nil {
					return charmcli.Usage(err)
				}
				if !known && !hasKindInReport(report.Resources, kind) {
					return charmcli.Usage(fmt.Errorf("unknown resource kind %q (available: %s)", args[0], strings.Join(availableKinds(report.Resources), ", ")))
				}
			}
			if len(args) == 2 {
				if !statusName.MatchString(args[1]) {
					return charmcli.Usage(fmt.Errorf("invalid resource name %q", args[1]))
				}
				name = args[1]
			}
			if kind != "" {
				if err := validatePoolFlag(kind, pool); err != nil {
					return charmcli.Usage(err)
				}
			} else if pool != "" {
				return charmcli.Usage(errors.New("--pool requires StorageVolume kind"))
			}

			if len(args) < 2 {
				if !state.runtime.Capabilities.Interactive {
					if len(args) == 0 {
						return charmcli.Usage(fmt.Errorf("describe requires <kind> <name> (available kinds: %s)", strings.Join(availableKinds(report.Resources), ", ")))
					}
					return charmcli.Usage(fmt.Errorf("describe %s requires <name>", kind))
				}
				if kind == "" {
					summaries := summarizeKinds(report.Resources)
					if len(summaries) == 0 {
						return charmcli.Failure(errors.New("deployment status contains no resources"))
					}
					opts := make([]ui.Option[string], 0, len(summaries))
					for _, s := range summaries {
						opts = append(opts, ui.Option[string]{
							Label: fmt.Sprintf("%s (%d)", s.Kind, s.Total),
							Value: s.Kind,
						})
					}
					kind, err = ui.Select(ctx, state.runtime, ui.SelectOptions[string]{
						Title:     "Select resource kind",
						Options:   opts,
						Filtering: len(opts) > 6,
					})
					if err != nil {
						return err
					}
				}
				candidates := selectResources(report.Resources, kind, "", pool)
				if len(candidates) == 0 {
					return charmcli.Failure(fmt.Errorf("no %s resources found", kind))
				}
				type resKey struct{ name, pool string }
				opts := make([]ui.Option[resKey], 0, len(candidates))
				for _, c := range candidates {
					label := c.Name
					if c.Pool != "" {
						label = c.Pool + "/" + c.Name
					}
					label = fmt.Sprintf("%s (%s)", label, c.Reconciliation.State)
					opts = append(opts, ui.Option[resKey]{Label: label, Value: resKey{name: c.Name, pool: c.Pool}})
				}
				chosen, selErr := ui.Select(ctx, state.runtime, ui.SelectOptions[resKey]{
					Title:     "Select " + kind,
					Options:   opts,
					Filtering: true,
				})
				if selErr != nil {
					return selErr
				}
				name = chosen.name
				pool = chosen.pool
			}

			selected := selectResources(report.Resources, kind, name, pool)
			if len(selected) == 0 {
				return charmcli.Failure(fmt.Errorf("%s %q not found", kind, name))
			}
			if len(selected) > 1 {
				return charmcli.Usage(errors.New("resource selector is ambiguous; use --pool to select a StorageVolume"))
			}
			return output.Write(cmd.OutOrStdout(), format, selected[0], output.Renderers[deploymentstatus.Resource]{
				Human: func(w io.Writer, res deploymentstatus.Resource) error {
					return renderResourceDescribe(w, res, state.runtime.Capabilities.Width)
				},
			})
		},
	}

	rf.addFlags(cmd)
	selector.AddFlags(cmd)
	cmd.Flags().StringVar(&pool, "pool", "", "Select a StorageVolume in this pool")
	return cmd
}

type deploymentDiffEntry struct {
	Kind    string                `json:"kind" yaml:"kind"`
	Name    string                `json:"name" yaml:"name"`
	Project string                `json:"project,omitempty" yaml:"project,omitempty"`
	Pool    string                `json:"pool,omitempty" yaml:"pool,omitempty"`
	Diff    deploymentstatus.Diff `json:"diff" yaml:"diff"`
}

type deploymentDiffPayload struct {
	Revision string                `json:"revision" yaml:"revision"`
	Drifted  []deploymentDiffEntry `json:"drifted" yaml:"drifted"`
}

func isActionableDiff(state string) bool {
	return !strings.EqualFold(state, "InSync") && !strings.EqualFold(state, "NotApplicable")
}

func newDiffCommand(state *cliState) *cobra.Command {
	var (
		rf         readbackFlags
		pool       string
		includeAll bool
	)
	selector := output.NewSelector(output.Human, output.Human, output.JSON, output.YAML)

	cmd := &cobra.Command{
		Use:   "diff [<kind> <name>]",
		Short: "Show managed-field drift",
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) == 0 || len(args) == 2 {
				return nil
			}
			return errors.New("diff expects either no arguments (all drifted resources) or <kind> <name>")
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			format, err := selector.Format()
			if err != nil {
				return charmcli.Usage(err)
			}
			var kind, name string
			if len(args) == 2 {
				var known bool
				kind, known, err = normalizeResourceKind(args[0])
				if err != nil {
					return charmcli.Usage(err)
				}
				_ = known
				if !statusName.MatchString(args[1]) {
					return charmcli.Usage(fmt.Errorf("invalid resource name %q", args[1]))
				}
				name = args[1]
				if err := validatePoolFlag(kind, pool); err != nil {
					return charmcli.Usage(err)
				}
			} else if pool != "" {
				return charmcli.Usage(errors.New("--pool can only be used with StorageVolume <name>"))
			}

			needLive, err := rf.validate(cmd, false)
			if err != nil {
				return charmcli.Usage(err)
			}
			ctx, cancel := state.commandContext(cmd.Context(), 20*time.Second)
			defer cancel()
			report, client, err := rf.load(ctx, needLive)
			if err != nil {
				return charmcli.Failure(err)
			}
			if client != nil {
				defer client.Close()
			}

			if len(args) == 2 {
				selected := selectResources(report.Resources, kind, name, pool)
				if len(selected) == 0 {
					return charmcli.Failure(fmt.Errorf("%s %q not found", kind, name))
				}
				if len(selected) > 1 {
					return charmcli.Usage(errors.New("resource selector is ambiguous; use --pool to select a StorageVolume"))
				}
				item := selected[0]
				if err := output.Write(cmd.OutOrStdout(), format, item.Diff, output.Renderers[deploymentstatus.Diff]{
					Human: func(w io.Writer, d deploymentstatus.Diff) error {
						return renderSingleDiff(w, item, d, state.runtime.Capabilities.Width)
					},
				}); err != nil {
					return charmcli.Failure(err)
				}
				if isActionableDiff(item.Diff.State) {
					return charmcli.Exit(1)
				}
				return nil
			}

			drifted := make([]deploymentDiffEntry, 0)
			actionableCount := 0
			for _, item := range report.Resources {
				actionable := isActionableDiff(item.Diff.State)
				if actionable {
					actionableCount++
				}
				if actionable || (includeAll && !strings.EqualFold(item.Diff.State, "InSync")) {
					drifted = append(drifted, deploymentDiffEntry{
						Kind:    item.Kind,
						Name:    item.Name,
						Project: item.Project,
						Pool:    item.Pool,
						Diff:    item.Diff,
					})
				}
			}
			payload := deploymentDiffPayload{Revision: report.ActiveRevision, Drifted: drifted}
			if err := output.Write(cmd.OutOrStdout(), format, payload, output.Renderers[deploymentDiffPayload]{
				Human: renderAllDiffs,
			}); err != nil {
				return charmcli.Failure(err)
			}
			if actionableCount > 0 {
				return charmcli.Exit(1)
			}
			return nil
		},
	}

	rf.addFlags(cmd)
	selector.AddFlags(cmd)
	cmd.Flags().StringVar(&pool, "pool", "", "Select a StorageVolume in this pool")
	cmd.Flags().BoolVar(&includeAll, "all", false, "Include NotApplicable resources in deployment-wide diff")
	return cmd
}

func normalizeResourceKind(raw string) (string, bool, error) {
	if !statusName.MatchString(raw) {
		return "", false, fmt.Errorf("invalid resource kind %q", raw)
	}
	switch strings.ToLower(raw) {
	case "instance", "instances":
		return "Instance", true, nil
	case "storagevolume", "storagevolumes", "volume", "volumes":
		return "StorageVolume", true, nil
	case "storagepool", "storagepools", "pool", "pools":
		return "StoragePool", true, nil
	case "network", "networks":
		return "Network", true, nil
	case "profile", "profiles":
		return "Profile", true, nil
	case "image", "images":
		return "Image", true, nil
	case "project", "projects":
		return "Project", true, nil
	case "configuration", "configurations":
		return "Configuration", true, nil
	case "certificate", "certificates":
		return "Certificate", true, nil
	case "dnsprovider", "dnsproviders":
		return "DNSProvider", true, nil
	case "secretprovider", "secretproviders":
		return "SecretProvider", true, nil
	case "incusops":
		return "IncusOps", true, nil
	default:
		return raw, false, nil
	}
}

func hasKindInReport(resources []deploymentstatus.Resource, kind string) bool {
	for _, r := range resources {
		if strings.EqualFold(r.Kind, kind) {
			return true
		}
	}
	return false
}

func availableKinds(resources []deploymentstatus.Resource) []string {
	seen := make(map[string]struct{})
	for _, r := range resources {
		seen[r.Kind] = struct{}{}
	}
	if len(seen) == 0 {
		return []string{"Instance", "StorageVolume", "StoragePool", "Network", "Profile", "Image", "Project", "Configuration"}
	}
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func validatePoolFlag(kind, pool string) error {
	if pool == "" {
		return nil
	}
	if !statusName.MatchString(pool) {
		return fmt.Errorf("invalid --pool name %q", pool)
	}
	if !strings.EqualFold(kind, "StorageVolume") {
		return errors.New("--pool is only valid for StorageVolume resources")
	}
	return nil
}

func selectResources(all []deploymentstatus.Resource, kind, name, pool string) []deploymentstatus.Resource {
	return slices.DeleteFunc(slices.Clone(all), func(item deploymentstatus.Resource) bool {
		return (kind != "" && !strings.EqualFold(kind, item.Kind)) ||
			(name != "" && name != item.Name) ||
			(pool != "" && pool != item.Pool)
	})
}

func conditionTone(state string) render.Tone {
	switch strings.ToLower(state) {
	case "verified", "insync", "running", "ready", "healthy", "present":
		return render.ToneSuccess
	case "pending", "stale", "drifted", "warning":
		return render.ToneWarning
	case "unhealthy", "failed", "error", "blocked", "unknown", "missing":
		return render.ToneError
	case "notapplicable":
		return render.ToneMuted
	default:
		return render.TonePlain
	}
}

func generationText(generation uint64) string {
	if generation == 0 {
		return "—"
	}
	return fmt.Sprintf("generation %d", generation)
}

func deliveryTone(state string) render.Tone {
	switch state {
	case deploymentstatus.ScopeApplied:
		return render.ToneSuccess
	case deploymentstatus.ScopePublished, deploymentstatus.ScopeUnavailable:
		return render.ToneWarning
	case deploymentstatus.ScopeRestartPending, deploymentstatus.ScopeUnconfirmed:
		return render.ToneError
	default:
		return render.ToneMuted
	}
}

func dashIfEmpty(value string) string {
	if value == "" {
		return "—"
	}
	return value
}

func renderDeploymentStatus(w io.Writer, report deploymentstatus.Deployment, width int) error {
	r := render.New(w)
	overall := deploymentstatus.Condition{State: deploymentstatus.Unknown, Reason: "status_unevaluated"}
	switch {
	case report.Verification != nil:
		overall = *report.Verification
	case report.Overall != nil:
		overall = *report.Overall
	}
	overallState, overallReason := overall.State, overall.Reason
	meta := []string{"release " + dashIfEmpty(report.Release.Version)}
	if overallReason != "" {
		meta = append(meta, overallReason)
	}
	for _, line := range r.ResourceHeaderLines(render.ResourceHeader{
		Name:   "deployment/" + report.Project,
		Status: render.Styled(overallState, conditionTone(overallState)),
		Meta:   meta,
	}, width) {
		_, _ = fmt.Fprintln(w, line)
	}
	_, _ = fmt.Fprintln(w)
	for _, line := range r.SectionLines("SUMMARY", width) {
		_, _ = fmt.Fprintln(w, line)
	}
	appliedDisplay := dashIfEmpty(report.AppliedRevision)
	if report.AppliedRevision == "" && report.ActiveRevision != "" {
		appliedDisplay = "— (not yet applied)"
	}
	details := []render.Detail{
		{Key: "Project", Value: dashIfEmpty(report.Project)},
		{Key: "Release", Value: dashIfEmpty(report.Release.Version)},
		{Key: "Active revision", Value: dashIfEmpty(report.ActiveRevision)},
		{Key: "Applied revision", Value: appliedDisplay},
	}
	if report.Source.CandidateRevision != "" && report.Source.CandidateRevision != report.ActiveRevision {
		details = append(details, render.Detail{
			Key:   "Candidate revision",
			Value: report.Source.CandidateRevision,
			Tone:  conditionTone(string(report.Source.State)),
		})
	}
	if report.Source.Reason != "" {
		sourceVal := strings.TrimSpace(string(report.Source.State) + " " + report.Source.Reason)
		details = append(details, render.Detail{
			Key:   "Source",
			Value: sourceVal,
			Tone:  conditionTone(string(report.Source.State)),
		})
		if report.Source.Detail != "" {
			details = append(details, render.Detail{Key: "Source detail", Value: report.Source.Detail})
		}
	}
	if report.Broker.State != "" {
		brokerVal := string(report.Broker.State)
		if report.Broker.PolicyGeneration > 0 {
			brokerVal = fmt.Sprintf("%s (gen %d)", brokerVal, report.Broker.PolicyGeneration)
		}
		details = append(details, render.Detail{Key: "Broker", Value: brokerVal, Tone: conditionTone(string(report.Broker.State))})
		if material := report.Broker.Material; material != (deploymentstatus.Condition{}) {
			details = append(details, render.Detail{Key: "Material", Value: strings.TrimSpace(material.State + " " + material.Reason), Tone: conditionTone(material.State)})
		}
	}
	for _, member := range report.MemberBrokers {
		details = append(details, memberBrokerDetail(member))
	}
	details = append(details, render.Detail{Key: "Published", Value: report.PublishedAt.Format(time.RFC3339)})
	for _, line := range r.DetailGridForWidth(details, width) {
		_, _ = fmt.Fprintln(w, line)
	}

	if len(report.Resources) > 0 {
		_, _ = fmt.Fprintln(w)
		for _, line := range r.SectionLines("RESOURCES", width) {
			_, _ = fmt.Fprintln(w, line)
		}
		_ = renderKindSummaryTable(w, summarizeKinds(report.Resources))
		if blockers := collectResourceBlockers(report.Resources); len(blockers) > 0 {
			_, _ = fmt.Fprintln(w)
			for _, line := range r.SectionLines("BLOCKERS", width) {
				_, _ = fmt.Fprintln(w, line)
			}
			_ = renderBlockerTable(w, blockers)
		}
	}

	if report.Verification != nil {
		_, _ = fmt.Fprintln(w)
		for _, line := range r.SectionLines("VERIFICATION", width) {
			_, _ = fmt.Fprintln(w, line)
		}
		_ = r.Table(w, render.Table{
			Headers: []string{"STATE", "REASON"},
			Rows: [][]render.Cell{{
				render.Styled(string(report.Verification.State), conditionTone(string(report.Verification.State))),
				render.Text(report.Verification.Reason),
			}},
		})
	} else if len(report.Conditions) > 0 {
		_, _ = fmt.Fprintln(w)
		for _, line := range r.SectionLines("CONDITIONS", width) {
			_, _ = fmt.Fprintln(w, line)
		}
		rows := make([][]render.Cell, 0, len(report.Conditions))
		for _, cond := range report.Conditions {
			rows = append(rows, []render.Cell{
				render.Styled(string(cond.State), conditionTone(string(cond.State))),
				render.Text(cond.Reason),
			})
		}
		_ = r.Table(w, render.Table{
			Headers: []string{"STATE", "REASON"},
			Rows:    rows,
		})
	}
	return nil
}

func renderKindSummaryTable(w io.Writer, summaries []kindSummary) error {
	r := render.New(w)
	if len(summaries) == 0 {
		_, _ = fmt.Fprintln(w, r.Muted("No resources recorded."))
		return nil
	}
	rows := make([][]render.Cell, 0, len(summaries))
	for _, s := range summaries {
		pendingTone := render.TonePlain
		if s.Pending > 0 {
			pendingTone = render.ToneWarning
		}
		otherTone := render.TonePlain
		if s.Other > 0 {
			otherTone = render.ToneError
		}
		rows = append(rows, []render.Cell{
			render.Text(s.Kind),
			render.Text(fmt.Sprintf("%d", s.Total)),
			render.Styled(fmt.Sprintf("%d", s.Verified), render.ToneSuccess),
			render.Styled(fmt.Sprintf("%d", s.Pending), pendingTone),
			render.Styled(fmt.Sprintf("%d", s.Other), otherTone),
		})
	}
	return r.Table(w, render.Table{
		Headers: []string{"KIND", "TOTAL", "VERIFIED", "PENDING", "OTHER"},
		Rows:    rows,
	})
}

func renderResourceTable(w io.Writer, resources []deploymentstatus.Resource, singleKind bool) error {
	r := render.New(w)
	if len(resources) == 0 {
		_, _ = fmt.Fprintln(w, r.Muted("No matching resources."))
		return nil
	}
	showPool := false
	projects := make(map[string]struct{})
	for _, item := range resources {
		if item.Pool != "" {
			showPool = true
		}
		if item.Project != "" {
			projects[item.Project] = struct{}{}
		}
	}
	showProject := len(projects) > 1

	headers := make([]string, 0, 6)
	if !singleKind {
		headers = append(headers, "KIND")
	}
	headers = append(headers, "NAME")
	if showProject {
		headers = append(headers, "PROJECT")
	}
	if showPool {
		headers = append(headers, "POOL")
	}
	headers = append(headers, "SYNC", "REASON")

	rows := make([][]render.Cell, 0, len(resources))
	for _, item := range resources {
		row := make([]render.Cell, 0, len(headers))
		if !singleKind {
			row = append(row, render.Text(item.Kind))
		}
		row = append(row, render.Text(item.Name))
		if showProject {
			row = append(row, render.Text(item.Project))
		}
		if showPool {
			row = append(row, render.Text(item.Pool))
		}
		row = append(row,
			render.Styled(string(item.Reconciliation.State), conditionTone(string(item.Reconciliation.State))),
			render.Text(item.Reconciliation.Reason),
		)
		rows = append(rows, row)
	}
	return r.Table(w, render.Table{
		Headers: headers,
		Rows:    rows,
	})
}

func renderResourceDescribe(w io.Writer, res deploymentstatus.Resource, width int) error {
	r := render.New(w)
	meta := []string{}
	if res.Project != "" {
		meta = append(meta, "project "+res.Project)
	}
	if res.Pool != "" {
		meta = append(meta, "pool "+res.Pool)
	}
	if res.Member != "" {
		meta = append(meta, "member "+res.Member)
	}
	if res.Retained {
		meta = append(meta, "retained")
	}
	for _, line := range r.ResourceHeaderLines(render.ResourceHeader{
		Name:   res.Kind + "/" + res.Name,
		Status: render.Styled(string(res.Reconciliation.State), conditionTone(string(res.Reconciliation.State))),
		Meta:   meta,
	}, width) {
		_, _ = fmt.Fprintln(w, line)
	}
	_, _ = fmt.Fprintln(w)
	for _, line := range r.SectionLines("STATE", width) {
		_, _ = fmt.Fprintln(w, line)
	}
	details := []render.Detail{
		{Key: "Accepted", Value: fmt.Sprintf("%t", res.Accepted)},
		{Key: "Accepted revision", Value: dashIfEmpty(res.AcceptedRevision)},
		{Key: "Applied revision", Value: dashIfEmpty(res.AppliedRevision)},
		{Key: "Observed state", Value: dashIfEmpty(res.Observed.State), Tone: conditionTone(res.Observed.State)},
	}
	if res.Observed.Power != "" {
		details = append(details, render.Detail{Key: "Observed power", Value: res.Observed.Power, Tone: conditionTone(res.Observed.Power)})
	}
	if res.Observed.Type != "" {
		details = append(details, render.Detail{Key: "Observed type", Value: res.Observed.Type})
	}
	details = append(details,
		render.Detail{Key: "Reconciliation", Value: reconciliationText(res.Reconciliation), Tone: conditionTone(string(res.Reconciliation.State))},
		render.Detail{Key: "Health", Value: strings.TrimSpace(string(res.Health.State) + " " + res.Health.Reason), Tone: conditionTone(string(res.Health.State))},
		render.Detail{Key: "Diff", Value: strings.TrimSpace(res.Diff.State + " " + res.Diff.Reason), Tone: conditionTone(res.Diff.State)},
	)
	if len(res.Diff.Fields) > 0 {
		details = append(details, render.Detail{Key: "Drifted fields", Value: strings.Join(res.Diff.Fields, ", "), Tone: render.ToneWarning})
	}
	if res.Detail != "" {
		details = append(details, render.Detail{Key: "Detail", Value: res.Detail, Tone: conditionTone(string(res.Reconciliation.State))})
	}
	if res.Reconciliation.State != "" && res.Reconciliation.State != deploymentstatus.Verified && res.Reconciliation.State != deploymentstatus.NotApplicable {
		kindLabel := "transient (waiting)"
		kindTone := render.ToneWarning
		if res.Actionable {
			kindLabel = "actionable error"
			kindTone = render.ToneError
		}
		details = append(details,
			render.Detail{Key: "Blocker", Value: humanBlockerSummary(res.Reconciliation.Reason, res.Detail), Tone: kindTone},
			render.Detail{Key: "Blocker type", Value: kindLabel, Tone: kindTone},
		)
	}
	if res.NextStep != "" {
		details = append(details, render.Detail{Key: "Next step", Value: res.NextStep})
	}
	if res.Certificate != nil && !res.Certificate.NotAfter.IsZero() {
		details = append(details, render.Detail{Key: "Certificate valid until", Value: res.Certificate.NotAfter.UTC().Format(time.RFC3339)})
	}
	for _, line := range r.DetailGridForWidth(details, width) {
		_, _ = fmt.Fprintln(w, line)
	}

	if certificate := res.Certificate; certificate != nil && certificate.Issuance.State != "" {
		rows := []render.Detail{
			{Key: "Issuance", Value: strings.TrimSpace(string(certificate.Issuance.State) + " " + certificate.Issuance.Reason)},
			{Key: "Issued generation", Value: dashIfEmpty(certificate.IssuedGeneration)},
		}
		for _, consumer := range certificate.Consumers {
			consumerName := consumer.Project + "/" + consumer.Instance
			if consumer.Member != "" {
				consumerName += " on " + consumer.Member
			}
			rows = append(rows,
				render.Detail{Key: consumerName + " " + consumer.Scope, Value: strings.TrimSpace(string(consumer.State) + " " + consumer.Reason)},
				render.Detail{Key: "Delivered generation", Value: dashIfEmpty(consumer.DeliveredGeneration)},
				render.Detail{Key: "Applied generation", Value: dashIfEmpty(consumer.AppliedGeneration)},
			)
		}
		_, _ = fmt.Fprintln(w)
		for _, line := range r.SectionLines("CERTIFICATE DELIVERY", width) {
			_, _ = fmt.Fprintln(w, line)
		}
		for _, line := range r.DetailGridForWidth(rows, width) {
			_, _ = fmt.Fprintln(w, line)
		}
	}

	if delivery := res.Configuration; delivery != nil {
		scope := func(name string, d deploymentstatus.ScopeDelivery) []render.Detail {
			return []render.Detail{
				{Key: name, Value: strings.TrimSpace(d.State + " " + d.Reason), Tone: deliveryTone(d.State)},
				{Key: name + " applied", Value: generationText(d.AppliedGeneration)},
				{Key: name + " published", Value: generationText(d.PublishedGeneration)},
			}
		}
		rows := append(scope("Restart scope", delivery.Restart), scope("Live scope", delivery.Live)...)
		if !delivery.CheckedAt.IsZero() {
			rows = append(rows, render.Detail{Key: "Checked", Value: delivery.CheckedAt.UTC().Format(time.RFC3339)})
		}
		_, _ = fmt.Fprintln(w)
		for _, line := range r.SectionLines("CONFIGURATION DELIVERY", width) {
			_, _ = fmt.Fprintln(w, line)
		}
		for _, line := range r.DetailGridForWidth(rows, width) {
			_, _ = fmt.Fprintln(w, line)
		}
	}

	if res.Desired != nil {
		desired := make([]render.Detail, 0)
		if res.Desired.InstanceType != "" {
			desired = append(desired, render.Detail{Key: "Instance type", Value: res.Desired.InstanceType})
		}
		if res.Desired.Architecture != "" {
			desired = append(desired, render.Detail{Key: "Architecture", Value: res.Desired.Architecture})
		}
		if res.Desired.PowerState != "" {
			desired = append(desired, render.Detail{Key: "Power state", Value: res.Desired.PowerState})
		}
		if res.Desired.RootLifecycle != "" {
			desired = append(desired, render.Detail{Key: "Root lifecycle", Value: res.Desired.RootLifecycle})
		}
		if res.Desired.UpdatePolicy != "" {
			desired = append(desired, render.Detail{Key: "Update policy", Value: res.Desired.UpdatePolicy})
		}
		if res.Desired.DeletionPolicy != "" {
			desired = append(desired, render.Detail{Key: "Deletion policy", Value: res.Desired.DeletionPolicy})
		}
		if len(res.Desired.Profiles) > 0 {
			desired = append(desired, render.Detail{Key: "Profiles", Value: strings.Join(res.Desired.Profiles, ", ")})
		}
		if len(res.Desired.Dependencies) > 0 {
			desired = append(desired, render.Detail{Key: "Dependencies", Value: strings.Join(res.Desired.Dependencies, ", ")})
		}
		if len(desired) > 0 {
			_, _ = fmt.Fprintln(w)
			for _, line := range r.SectionLines("DESIRED", width) {
				_, _ = fmt.Fprintln(w, line)
			}
			for _, line := range r.DetailGridForWidth(desired, width) {
				_, _ = fmt.Fprintln(w, line)
			}
		}
	}
	return nil
}

func renderSingleDiff(w io.Writer, item deploymentstatus.Resource, diff deploymentstatus.Diff, width int) error {
	r := render.New(w)
	for _, line := range r.ResourceHeaderLines(render.ResourceHeader{
		Name:   item.Kind + "/" + item.Name,
		Status: render.Styled(diff.State, conditionTone(diff.State)),
		Meta:   []string{diff.Reason},
	}, width) {
		_, _ = fmt.Fprintln(w, line)
	}
	if len(diff.Fields) > 0 {
		_, _ = fmt.Fprintln(w)
		for _, field := range diff.Fields {
			_, _ = fmt.Fprintf(w, "  %s\n", r.Warning(field))
		}
	}
	return nil
}

func renderAllDiffs(w io.Writer, payload deploymentDiffPayload) error {
	r := render.New(w)
	if len(payload.Drifted) == 0 {
		_, _ = fmt.Fprintln(w, r.Success("No drift detected."))
		return nil
	}
	hasFields := false
	for _, entry := range payload.Drifted {
		if len(entry.Diff.Fields) > 0 {
			hasFields = true
			break
		}
	}
	headers := []string{"KIND", "NAME", "STATE", "REASON"}
	if hasFields {
		headers = append(headers, "FIELDS")
	}
	rows := make([][]render.Cell, 0, len(payload.Drifted))
	for _, entry := range payload.Drifted {
		row := []render.Cell{
			render.Text(entry.Kind),
			render.Text(entry.Name),
			render.Styled(entry.Diff.State, conditionTone(entry.Diff.State)),
			render.Text(entry.Diff.Reason),
		}
		if hasFields {
			row = append(row, render.Text(strings.Join(entry.Diff.Fields, ", ")))
		}
		rows = append(rows, row)
	}
	return r.Table(w, render.Table{
		Headers: headers,
		Rows:    rows,
	})
}

func readStatusFile(file string) (deploymentstatus.Deployment, error) {
	root, err := os.OpenRoot(filepath.Dir(file))
	if err != nil {
		return deploymentstatus.Deployment{}, err
	}
	defer func() { _ = root.Close() }()
	data, err := policy.ReadFile(root, filepath.Base(file), deploymentstatus.MaxBytes)
	if err != nil {
		return deploymentstatus.Deployment{}, err
	}
	return deploymentstatus.Decode(bytes.NewReader(data))
}

// memberBrokerDetail is the human line of one member broker, from the same
// document the machine formats print.
func memberBrokerDetail(member deploymentstatus.MemberBroker) render.Detail {
	value := strings.TrimSpace(member.State + " " + member.Reason)
	if member.PolicyGeneration > 0 {
		value = fmt.Sprintf("%s (gen %d)", value, member.PolicyGeneration)
	}
	if member.AckFailure != "" {
		value += ", " + member.AckFailure
		if member.ClockAheadMS > 0 {
			value += fmt.Sprintf(" (%d ms ahead)", member.ClockAheadMS)
		}
	}
	if member.ReleaseHeld {
		value += ", earlier release"
	}
	return render.Detail{Key: "Broker " + member.Member, Value: value, Tone: conditionTone(member.State)}
}

// reconciliationText renders a condition with the redacted cause of a refused
// native change, when the status carries one.
func reconciliationText(c deploymentstatus.Condition) string {
	text := strings.TrimSpace(string(c.State) + " " + c.Reason)
	if c.Detail != "" {
		text += ": " + c.Detail
	}
	return text
}

func collectResourceBlockers(resources []deploymentstatus.Resource) []deploymentstatus.Resource {
	var blockers []deploymentstatus.Resource
	for _, res := range resources {
		if strings.EqualFold(res.Reconciliation.State, deploymentstatus.Verified) ||
			strings.EqualFold(res.Reconciliation.State, deploymentstatus.NotApplicable) {
			continue
		}
		blockers = append(blockers, res)
	}
	return blockers
}

func renderBlockerTable(w io.Writer, blockers []deploymentstatus.Resource) error {
	r := render.New(w)
	rows := make([][]render.Cell, 0, len(blockers))
	for _, res := range blockers {
		name := res.Kind + "/" + res.Name
		if res.Member != "" {
			name += " (" + res.Member + ")"
		}
		kindLabel := "Transient"
		kindTone := render.ToneWarning
		if res.Actionable {
			kindLabel = "Actionable"
			kindTone = render.ToneError
		}
		detail := humanBlockerSummary(res.Reconciliation.Reason, res.Detail)
		if res.Reconciliation.Reason != "instance_exited_after_start" &&
			res.AppliedRevision == "" && res.Observed.State == "Present" && res.Observed.Power == "Stopped" &&
			!strings.Contains(detail, "ops-file-*") {
			detail += " (Applied revision: —; Configuration/ops-file-* not yet applied)"
		}
		next := dashIfEmpty(res.NextStep)
		rows = append(rows, []render.Cell{
			render.Text(name),
			render.Styled(kindLabel, kindTone),
			render.Text(detail),
			render.Text(next),
		})
	}
	return r.Table(w, render.Table{
		Headers: []string{"RESOURCE", "TYPE", "BLOCKER", "NEXT STEP"},
		Rows:    rows,
	})
}


func humanReasonLabel(reason string) string {
	switch reason {
	case "secret_key_missing":
		return "Missing secret"
	case "secret_material_denied":
		return "Secret access denied"
	case "secret_provider_error":
		return "Secret provider error"
	case "secret_material_pending":
		return "Waiting for secret delivery"
	case "secret_binding_pending", "bound_instance_stage_pending", "bound_instance_transition_pending", "secret_stager_unavailable":
		return "Waiting for secret setup"
	case "secret_binding_revoked":
		return "Secret access revoked"
	case "secret_binding_restart_disabled":
		return "Instance restart disabled for secret update"
	case "secret_start_paced":
		return "Waiting before retrying instance start"
	case "secret_mount_forbidden_by_project":
		return "Project forbids secret mount"
	case "policy_not_prepared", "policy_bundle_stale", "policy_binding_missing", "policy_revocation_pending":
		return "Waiting for secret broker sync"
	case "policy_revision_changed":
		return "Secret configuration updated; retrying"
	case "broker_ack_missing":
		return "Waiting for secret broker acknowledgement"
	case "broker_material_unconfirmed":
		return "Waiting for secret broker confirmation"
	case "broker_material_push_blocked":
		return "Secret delivery to broker blocked"
	case "bound_recovery_pending":
		return "Waiting for secret broker confirmation"
	case "binding_provider_unsupported":
		return "Unsupported secret provider"
	case "instance_exited_after_start":
		return "Container exited after start"
	case "dependency_pending":
		return "Waiting for dependency"
	case "member_unavailable":
		return "Cluster member unavailable"
	case "member_rejected":
		return "Cluster member rejected placement"
	case "member_launch_unavailable", "member_broker_pending":
		return "Waiting for member secret broker"
	case "adoption_approval_required":
		return "Adoption approval required"
	case "adoption_unavailable":
		return "Adoption unavailable"
	case "name_conflict":
		return "Resource name conflict"
	case "ownership_conflict":
		return "Resource ownership conflict"
	case "file_mount_conflict":
		return "Overlapping file or mount path"
	case "live_file_update_unsupported":
		return "Restart required for file update"
	case "file_update_pending":
		return "File update pending"
	case "file_projection_unavailable":
		return "File projection unavailable"
	case "image_import_unavailable":
		return "Image import failed"
	case "image_update_pending":
		return "Image update pending"
	case "image_rebuild_snapshots_present":
		return "Snapshots block image rebuild"
	case "project_unavailable":
		return "Incus project missing"
	case "network_unavailable":
		return "Incus network missing"
	case "network_change_requires_migration":
		return "Network change requires migration"
	case "pool_unavailable":
		return "Incus storage pool missing"
	case "management_storage_protected":
		return "Protected management storage referenced"
	case "apply_paused":
		return "Reconciliation paused"
	case "postcondition_unverified":
		return "Waiting for resource state to settle"
	case "native_change_rejected":
		return "Incus rejected change"
	case "native_change_failed":
		return "Incus change failed"
	case "native_effect_unconfirmed", "native_state_unverified":
		return "Incus operation unconfirmed"
	case "lifecycle_change_required":
		return "Lifecycle policy blocks change"
	case "authority_unavailable":
		return "Waiting for controller lock"
	case "apply_blocked":
		return "Apply blocked"
	case "":
		return "Pending"
	default:
		text := strings.ReplaceAll(reason, "_", " ")
		return strings.ToUpper(text[:1]) + text[1:]
	}
}

func humanBlockerSummary(reason, detail string) string {
	label := humanReasonLabel(reason)
	detail = strings.TrimSpace(detail)
	if detail == "" {
		return label
	}
	lowerDetail := strings.ToLower(detail)
	lowerLabel := strings.ToLower(label)
	if strings.HasPrefix(lowerDetail, lowerLabel) ||
		strings.HasPrefix(lowerDetail, "missing secret") ||
		strings.HasPrefix(lowerDetail, "waiting for ") ||
		strings.HasPrefix(lowerDetail, "access denied") ||
		strings.HasPrefix(lowerDetail, "unable to ") ||
		strings.HasPrefix(lowerDetail, "secret configuration ") ||
		strings.HasPrefix(lowerDetail, "container exited") {
		return detail
	}
	return label + ": " + detail
}
