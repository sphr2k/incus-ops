package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/deploymentstatus"
	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/management"
	"github.com/sphr2k/incus-ops/internal/policy"
)

var statusName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,62}$`)

func runStatusCommand(command string, args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("incus-ops "+command, flag.ContinueOnError)
	flags.SetOutput(stderr)
	var cfg incusapi.Config
	flags.StringVar(&cfg.Endpoint, "endpoint", "", "Incus HTTPS origin")
	flags.StringVar(&cfg.Project, "project", "", "Incus project")
	serverCert := flags.String("server-cert", "", "Pinned server certificate file")
	clientCert := flags.String("client-cert", "", "Incus client certificate file")
	clientKey := flags.String("client-key", "", "Incus client private key file")
	file := flags.String("status-file", "", "Status from a trusted read-only export")
	reconciler := flags.String("reconciler", "", "Reconciler instance for operator File API retrieval")
	output := flags.String("o", "text", "Output format: text or json")
	var expectedRevision, expectedDigest, pool string
	if command == "status" {
		flags.StringVar(&expectedRevision, "expect-revision", "", "Exact desired deployment Git commit")
		flags.StringVar(&expectedDigest, "expect-digest", "", "Exact runtime OCI index or platform digest")
	}
	if command != "status" {
		flags.StringVar(&pool, "pool", "", "Select a StorageVolume in this pool")
	}
	flags.Usage = func() {
		_, _ = fmt.Fprintf(flags.Output(), "Usage: incus-ops %s [options]\n", statusUsage(command))
		flags.PrintDefaults()
	}
	var selectors []string
	if command != "status" {
		for len(args) > 0 && !strings.HasPrefix(args[0], "-") {
			selectors = append(selectors, args[0])
			args = args[1:]
		}
	}
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	selectors = append(selectors, flags.Args()...)
	strict := expectedRevision != "" || expectedDigest != ""
	flags.Visit(func(entry *flag.Flag) {
		strict = strict || entry.Name == "expect-revision" || entry.Name == "expect-digest"
	})
	if *output != "text" && *output != "json" ||
		!validStatusSelectors(command, selectors) ||
		pool != "" && (!statusName.MatchString(pool) || !strings.EqualFold(selectors[0], "StorageVolume")) ||
		strict && (!deploymentstatus.ValidCommit(expectedRevision) || !deploymentstatus.ValidDigest(expectedDigest)) ||
		(*file == "") == (*reconciler == "") || *reconciler != "" && !statusName.MatchString(*reconciler) {
		_, _ = fmt.Fprintln(stderr, "invalid status options or resource selector")
		flags.Usage()
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var client *incusapi.Client
	if strict || *reconciler != "" || cfg.Endpoint != "" || cfg.Project != "" || *serverCert != "" || *clientCert != "" || *clientKey != "" {
		if cfg.Endpoint == "" || cfg.Project == "" || *serverCert == "" || *clientCert == "" || *clientKey == "" {
			_, _ = fmt.Fprintln(stderr, "live status requires endpoint, project and three TLS files")
			return 2
		}
		for _, cert := range []struct {
			path   string
			target *string
		}{{*serverCert, &cfg.ServerCertPEM}, {*clientCert, &cfg.ClientCertPEM}, {*clientKey, &cfg.ClientKeyPEM}} {
			data, err := os.ReadFile(cert.path)
			if err != nil {
				_, _ = fmt.Fprintln(stderr, "status could not read TLS files")
				return 1
			}
			*cert.target = string(data)
		}
		var err error
		client, err = incusapi.ConnectReadback(ctx, cfg)
		if err != nil {
			_, _ = fmt.Fprintln(stderr, "status could not establish authenticated Incus connection")
			return 1
		}
		defer client.Close()
	}
	var report deploymentstatus.Deployment
	var err error
	if *file != "" {
		report, err = readStatusFile(*file)
	} else {
		report, err = client.ReadDeploymentStatus(ctx, *reconciler)
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "could not read compatible deployment status")
		return 1
	}
	if client != nil {
		server, err := incusapi.ServerIdentity(cfg.ServerCertPEM)
		if err != nil || report.ServerID != server || report.Project != cfg.Project {
			_, _ = fmt.Fprintln(stderr, "deployment status belongs to a different server or project")
			return 1
		}
	}
	if *reconciler != "" {
		for _, role := range report.Release.Roles {
			if role.Role == "reconciler" && role.Name != *reconciler {
				_, _ = fmt.Fprintln(stderr, "deployment status belongs to a different reconciler")
				return 1
			}
		}
	}
	if strict {
		check := report.Evaluate(time.Now(), expectedRevision, expectedDigest)
		if check.State == deploymentstatus.Verified {
			check = verifyNativeStatus(ctx, client, report, expectedRevision, expectedDigest)
		}
		report.Verification = &check
	}
	if err := writeStatus(stdout, command, *output, selectors, pool, report); err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	if strict && report.Verification.State != deploymentstatus.Verified {
		return 3
	}
	return 0
}

func statusUsage(command string) string {
	switch command {
	case "get":
		return command + " <kind> [name]"
	case "describe", "diff":
		return command + " <kind> <name>"
	default:
		return command
	}
}

func validStatusSelectors(command string, args []string) bool {
	switch command {
	case "status":
		return len(args) == 0
	case "get":
		return (len(args) == 1 || len(args) == 2) && statusName.MatchString(args[0]) &&
			(len(args) == 1 || statusName.MatchString(args[1]))
	default:
		return len(args) == 2 && statusName.MatchString(args[0]) && statusName.MatchString(args[1])
	}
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

func writeStatus(output io.Writer, command, format string, args []string, pool string, report deploymentstatus.Deployment) error {
	encoder := json.NewEncoder(output)
	if time.Since(report.PublishedAt) > deploymentstatus.MaxAge || time.Now().Before(report.PublishedAt) {
		report.Conditions = append(report.Conditions, deploymentstatus.Condition{State: deploymentstatus.Unknown, Reason: "status_stale"})
		for i := range report.Resources {
			report.Resources[i].Observed.State = "Stale"
			report.Resources[i].Reconciliation = deploymentstatus.Condition{State: deploymentstatus.Unknown, Reason: "status_stale"}
			report.Resources[i].Diff = deploymentstatus.Diff{State: "Stale", Reason: "status_stale"}
		}
	}
	if command == "status" {
		if format == "json" {
			return encoder.Encode(report)
		}
		_, err := fmt.Fprintf(output, "Project\t%s\nActive revision\t%s\nApplied revision\t%s\nRelease\t%s\nPublished\t%s\n",
			report.Project, report.ActiveRevision, report.AppliedRevision, report.Release.Version, report.PublishedAt.Format(time.RFC3339))
		if err != nil {
			return err
		}
		if report.Verification != nil {
			_, err = fmt.Fprintln(output, report.Verification.State, report.Verification.Reason)
			return err
		}
		for _, condition := range report.Conditions {
			if _, err := fmt.Fprintln(output, condition.State, condition.Reason); err != nil {
				return err
			}
		}
		return nil
	}
	selected := slices.DeleteFunc(slices.Clone(report.Resources), func(item deploymentstatus.Resource) bool {
		return !strings.EqualFold(args[0], item.Kind) || len(args) == 2 && args[1] != item.Name || pool != "" && pool != item.Pool
	})
	if len(args) == 2 && len(selected) == 0 {
		return errors.New("resource selector matched no resource")
	}
	if len(args) == 2 && len(selected) > 1 {
		return errors.New("resource selector is ambiguous; use --pool to select a StorageVolume")
	}
	if command == "describe" {
		if format == "text" {
			encoder.SetIndent("", "  ")
		}
		return encoder.Encode(selected[0])
	}
	if command == "diff" {
		diff := selected[0].Diff
		if format == "json" {
			return encoder.Encode(diff)
		}
		_, err := fmt.Fprintln(output, diff.State, diff.Reason, strings.Join(diff.Fields, ", "))
		return err
	}
	if format == "json" {
		return encoder.Encode(struct {
			SchemaVersion int                         `json:"schemaVersion"`
			Revision      string                      `json:"revision"`
			PublishedAt   time.Time                   `json:"publishedAt"`
			Resources     []deploymentstatus.Resource `json:"resources"`
		}{report.SchemaVersion, report.ActiveRevision, report.PublishedAt, append([]deploymentstatus.Resource{}, selected...)})
	}
	table := tabwriter.NewWriter(output, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(table, "KIND\tNAME\tPROJECT\tPOOL\tSYNC\tREASON")
	for _, item := range selected {
		_, _ = fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\t%s\n",
			item.Kind, item.Name, item.Project, item.Pool, item.Reconciliation.State, item.Reconciliation.Reason)
	}
	return table.Flush()
}
