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
	"strings"
	"time"

	"github.com/lxc/incus/v7/shared/api"
	"github.com/spf13/cobra"
	"github.com/sphr2k/charmcli"
	"github.com/sphr2k/charmcli/output"
	"github.com/sphr2k/charmcli/render"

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
}

func (f *readbackFlags) addFlags(cmd *cobra.Command) {
	cmd.Flags().StringVar(&f.endpoint, "endpoint", "", "Incus HTTPS origin")
	cmd.Flags().StringVar(&f.project, "project", "", "Incus project")
	cmd.Flags().StringVar(&f.reconciler, "reconciler", "", "Reconciler instance for operator File API retrieval")
	cmd.Flags().StringVar(&f.serverCert, "server-cert", "", "Pinned server certificate file")
	cmd.Flags().StringVar(&f.clientCert, "client-cert", "", "Incus client certificate file")
	cmd.Flags().StringVar(&f.clientKey, "client-key", "", "Incus client private key file")
	cmd.Flags().StringVar(&f.statusFile, "status-file", "", "Status from a trusted read-only export")
}

func (f *readbackFlags) validate(strict bool) (bool, error) {
	if f.statusFile == "" && f.reconciler == "" {
		return false, errors.New("either --status-file or --reconciler is required")
	}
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

func (f *readbackFlags) load(ctx context.Context, needLive bool) (deploymentstatus.Deployment, *incusapi.Client, error) {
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
		return markStaleIfNeeded(report), client, nil
	}

	report, err := f.readReport(ctx, nil)
	if err != nil {
		return deploymentstatus.Deployment{}, nil, err
	}
	return markStaleIfNeeded(report), nil, nil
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

func markStaleIfNeeded(report deploymentstatus.Deployment) deploymentstatus.Deployment {
	if time.Since(report.PublishedAt) > deploymentstatus.MaxAge || time.Now().Before(report.PublishedAt) {
		report.Conditions = append(report.Conditions, deploymentstatus.Condition{State: deploymentstatus.Unknown, Reason: "status_stale"})
		for i := range report.Resources {
			report.Resources[i].Observed.State = "Stale"
			report.Resources[i].Reconciliation = deploymentstatus.Condition{State: deploymentstatus.Unknown, Reason: "status_stale"}
			report.Resources[i].Diff = deploymentstatus.Diff{State: "Stale", Reason: "status_stale"}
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
			needLive, err := rf.validate(strict)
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
			if strict {
				check := report.Evaluate(time.Now(), expectedRevision, expectedDigest)
				if check.State == deploymentstatus.Verified {
					check = verifyNativeStatus(ctx, client, report, expectedRevision, expectedDigest)
				}
				report.Verification = &check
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

func newGetCommand(state *cliState) *cobra.Command {
	var (
		rf   readbackFlags
		pool string
	)
	selector := output.NewSelector(output.Human, output.Human, output.JSON, output.YAML)

	cmd := &cobra.Command{
		Use:   "get <kind> [name]",
		Short: "List accepted resources and their sync state",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			format, err := selector.Format()
			if err != nil {
				return charmcli.Usage(err)
			}
			kind, err := normalizeResourceKind(args[0])
			if err != nil {
				return charmcli.Usage(err)
			}
			name := ""
			if len(args) == 2 {
				if !statusName.MatchString(args[1]) {
					return charmcli.Usage(fmt.Errorf("invalid resource name %q", args[1]))
				}
				name = args[1]
			}
			if err := validatePoolFlag(kind, pool); err != nil {
				return charmcli.Usage(err)
			}
			needLive, err := rf.validate(false)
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
			return output.Write(cmd.OutOrStdout(), format, payload, output.Renderers[getPayload]{
				Human: func(w io.Writer, p getPayload) error {
					return renderResourceTable(w, p.Resources)
				},
			})
		},
	}

	rf.addFlags(cmd)
	selector.AddFlags(cmd)
	cmd.Flags().StringVar(&pool, "pool", "", "Select a StorageVolume in this pool")
	return cmd
}

func newDescribeCommand(state *cliState) *cobra.Command {
	var (
		rf   readbackFlags
		pool string
	)
	selector := output.NewSelector(output.Human, output.Human, output.JSON, output.YAML)

	cmd := &cobra.Command{
		Use:   "describe <kind> <name>",
		Short: "Show detailed desired and observed resource state",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			format, err := selector.Format()
			if err != nil {
				return charmcli.Usage(err)
			}
			kind, err := normalizeResourceKind(args[0])
			if err != nil {
				return charmcli.Usage(err)
			}
			if !statusName.MatchString(args[1]) {
				return charmcli.Usage(fmt.Errorf("invalid resource name %q", args[1]))
			}
			if err := validatePoolFlag(kind, pool); err != nil {
				return charmcli.Usage(err)
			}
			needLive, err := rf.validate(false)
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
			selected := selectResources(report.Resources, kind, args[1], pool)
			if len(selected) == 0 {
				return charmcli.Failure(fmt.Errorf("%s %q not found", kind, args[1]))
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

func newDiffCommand(state *cliState) *cobra.Command {
	var (
		rf   readbackFlags
		pool string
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
				kind, err = normalizeResourceKind(args[0])
				if err != nil {
					return charmcli.Usage(err)
				}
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

			needLive, err := rf.validate(false)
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
				if !strings.EqualFold(item.Diff.State, "InSync") {
					return charmcli.Exit(1)
				}
				return nil
			}

			drifted := make([]deploymentDiffEntry, 0)
			for _, item := range report.Resources {
				if !strings.EqualFold(item.Diff.State, "InSync") {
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
			if len(drifted) > 0 {
				return charmcli.Exit(1)
			}
			return nil
		},
	}

	rf.addFlags(cmd)
	selector.AddFlags(cmd)
	cmd.Flags().StringVar(&pool, "pool", "", "Select a StorageVolume in this pool")
	return cmd
}

func normalizeResourceKind(raw string) (string, error) {
	if !statusName.MatchString(raw) {
		return "", fmt.Errorf("invalid resource kind %q", raw)
	}
	switch strings.ToLower(raw) {
	case "instance", "instances":
		return "Instance", nil
	case "storagevolume", "storagevolumes", "volume", "volumes":
		return "StorageVolume", nil
	case "storagepool", "storagepools", "pool", "pools":
		return "StoragePool", nil
	case "network", "networks":
		return "Network", nil
	case "profile", "profiles":
		return "Profile", nil
	case "image", "images":
		return "Image", nil
	case "project", "projects":
		return "Project", nil
	case "configuration", "configurations":
		return "Configuration", nil
	case "incusops":
		return "IncusOps", nil
	default:
		return raw, nil
	}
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
		return !strings.EqualFold(kind, item.Kind) ||
			(name != "" && name != item.Name) ||
			(pool != "" && pool != item.Pool)
	})
}

func conditionTone(state string) render.Tone {
	switch strings.ToLower(state) {
	case "verified", "insync", "running", "ready", "healthy":
		return render.ToneSuccess
	case "pending", "stale", "drifted", "warning":
		return render.ToneWarning
	case "unhealthy", "failed", "error", "blocked", "unknown":
		return render.ToneError
	default:
		return render.TonePlain
	}
}

func renderDeploymentStatus(w io.Writer, report deploymentstatus.Deployment, width int) error {
	r := render.New(w)
	overallState := "Healthy"
	overallReason := ""
	if report.Verification != nil {
		overallState = string(report.Verification.State)
		overallReason = report.Verification.Reason
	} else if len(report.Conditions) > 0 {
		overallState = string(report.Conditions[0].State)
		overallReason = report.Conditions[0].Reason
	}
	meta := []string{"release " + report.Release.Version}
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
	details := []render.Detail{
		{Key: "Project", Value: report.Project},
		{Key: "Active revision", Value: report.ActiveRevision},
		{Key: "Applied revision", Value: report.AppliedRevision},
		{Key: "Release", Value: report.Release.Version},
		{Key: "Published", Value: report.PublishedAt.Format(time.RFC3339)},
	}
	for _, line := range r.DetailGridForWidth(details, width) {
		_, _ = fmt.Fprintln(w, line)
	}
	if report.Verification != nil {
		_, _ = fmt.Fprintln(w)
		for _, line := range r.SectionLines("VERIFICATION", width) {
			_, _ = fmt.Fprintln(w, line)
		}
		_, _ = fmt.Fprintf(w, "%s %s\n", r.Style(string(report.Verification.State), conditionTone(string(report.Verification.State))), report.Verification.Reason)
	} else if len(report.Conditions) > 0 {
		_, _ = fmt.Fprintln(w)
		for _, line := range r.SectionLines("CONDITIONS", width) {
			_, _ = fmt.Fprintln(w, line)
		}
		for _, cond := range report.Conditions {
			_, _ = fmt.Fprintf(w, "%s %s\n", r.Style(string(cond.State), conditionTone(string(cond.State))), cond.Reason)
		}
	}
	return nil
}

func renderResourceTable(w io.Writer, resources []deploymentstatus.Resource) error {
	r := render.New(w)
	if len(resources) == 0 {
		_, _ = fmt.Fprintln(w, r.Muted("No matching resources."))
		return nil
	}
	rows := make([][]render.Cell, 0, len(resources))
	for _, item := range resources {
		rows = append(rows, []render.Cell{
			render.Text(item.Kind),
			render.Text(item.Name),
			render.Text(item.Project),
			render.Text(item.Pool),
			render.Styled(string(item.Reconciliation.State), conditionTone(string(item.Reconciliation.State))),
			render.Text(item.Reconciliation.Reason),
		})
	}
	return r.Table(w, render.Table{
		Headers: []string{"KIND", "NAME", "PROJECT", "POOL", "SYNC", "REASON"},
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
		{Key: "Accepted revision", Value: res.AcceptedRevision},
		{Key: "Applied revision", Value: res.AppliedRevision},
		{Key: "Observed state", Value: res.Observed.State, Tone: conditionTone(res.Observed.State)},
		{Key: "Reconciliation", Value: strings.TrimSpace(string(res.Reconciliation.State) + " " + res.Reconciliation.Reason), Tone: conditionTone(string(res.Reconciliation.State))},
		{Key: "Health", Value: strings.TrimSpace(string(res.Health.State) + " " + res.Health.Reason), Tone: conditionTone(string(res.Health.State))},
		{Key: "Diff", Value: strings.TrimSpace(res.Diff.State + " " + res.Diff.Reason), Tone: conditionTone(res.Diff.State)},
	}
	if len(res.Diff.Fields) > 0 {
		details = append(details, render.Detail{Key: "Drifted fields", Value: strings.Join(res.Diff.Fields, ", "), Tone: render.ToneWarning})
	}
	for _, line := range r.DetailGridForWidth(details, width) {
		_, _ = fmt.Fprintln(w, line)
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
	rows := make([][]render.Cell, 0, len(payload.Drifted))
	for _, entry := range payload.Drifted {
		rows = append(rows, []render.Cell{
			render.Text(entry.Kind),
			render.Text(entry.Name),
			render.Styled(entry.Diff.State, conditionTone(entry.Diff.State)),
			render.Text(entry.Diff.Reason),
			render.Text(strings.Join(entry.Diff.Fields, ", ")),
		})
	}
	return r.Table(w, render.Table{
		Headers: []string{"KIND", "NAME", "STATE", "REASON", "FIELDS"},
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

type statusInventory interface {
	ListInstances(context.Context) ([]api.Instance, error)
}

func verifyNativeStatus(ctx context.Context, live statusInventory, report deploymentstatus.Deployment, rev, digest string) deploymentstatus.Condition {
	instances, err := live.ListInstances(ctx)
	if err != nil {
		return deploymentstatus.Condition{State: deploymentstatus.Unknown, Reason: "live_inventory_unverified"}
	}
	if management.HandoffWorkerPresent(instances) {
		return deploymentstatus.Condition{State: deploymentstatus.Pending, Reason: "live_handoff_unverified"}
	}
	byName := make(map[string]*api.Instance, len(instances))
	for i := range instances {
		if byName[instances[i].Name] != nil {
			return deploymentstatus.Condition{State: deploymentstatus.Unknown, Reason: "live_inventory_unverified"}
		}
		byName[instances[i].Name] = &instances[i]
	}
	for _, role := range report.Release.Roles {
		if !statusName.MatchString(role.Name) {
			return deploymentstatus.Condition{State: deploymentstatus.Unknown, Reason: "roles_unverified"}
		}
		current := management.RoleObservation(byName[role.Name], role.Role, role.Name, report.Project, report.ControllerID, report.Release.ManagementIdentity)
		if current.State != "Running" || current.Architecture != role.Architecture || current.Fingerprint != role.Fingerprint ||
			!current.StartedAt.Equal(role.StartedAt) {
			return deploymentstatus.Condition{State: deploymentstatus.Unhealthy, Reason: "live_role_changed"}
		}
	}
	return report.Evaluate(time.Now(), rev, digest)
}
