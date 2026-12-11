package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/journal"
)

// runClusterMigration rehearses the automatic journal migration on a private
// copy. The runtime itself migrates on its first start with -cluster-config.
func runClusterMigration(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("reconcile migrate-cluster", flag.ContinueOnError)
	fs.SetOutput(stderr)
	path := fs.String("journal", "", "Standalone journal to rehearse; it is copied and never written")
	config := fs.String("cluster-config", "", "Absolute path of the JSON member enrollment file")
	controller := fs.String("controller-id", "", "Controller UUID the journal belongs to")
	dryRun := fs.Bool("dry-run", false, "Migrate a private copy and print a summary (required)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	id, err := uuid.Parse(*controller)
	if err != nil || id == uuid.Nil || fs.NArg() != 0 || !filepath.IsAbs(*path) || *config == "" {
		_, _ = fmt.Fprintln(stderr, "migrate-cluster requires an absolute journal path, a cluster config and the controller ID")
		return 2
	}
	if !*dryRun {
		_, _ = fmt.Fprintln(stderr, "migrate-cluster only rehearses with -dry-run; the runtime migrates on its first start with -cluster-config")
		return 2
	}
	cluster, err := readClusterConfig(*config, id)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	report, err := journal.DryRunClusterMigration(ctx, *path, id, cluster.Migration())
	writeMigrationReport(stdout, report)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "dry run failed: %v\n", err)
		return 1
	}
	_, _ = fmt.Fprintln(stdout, "result: the journal would migrate; nothing was written beside the input")
	return 0
}

func writeMigrationReport(w io.Writer, r journal.ClusterMigrationReport) {
	lines := []struct {
		name  string
		value any
	}{
		{"member", r.Member},
		{"already cluster", r.AlreadyCluster},
		{"active generation", r.Generation},
		{"instance records", r.Instances},
		{"volume records", r.Volumes},
		{"pending intents", r.PendingIntents},
		{"applied records", r.AppliedRecords},
		{"retired intents", r.RetiredIntents},
		{"launch records", r.Launches},
		{"snapshot instances", r.SnapshotInstances},
		{"snapshot volumes", r.SnapshotVolumes},
		{"prune disabled in snapshot", r.PruneDisabled},
		{"dropped stale prune targets", r.DroppedPruneTargets},
		{"broker policy moved to member", r.PolicyMoved},
		{"refresh claims", r.RefreshClaims},
		{"bound instances", r.Bound},
		{"staged images", r.Images},
		{"disk imports", r.DiskImports},
	}
	for _, line := range lines {
		_, _ = fmt.Fprintf(w, "%s: %v\n", line.name, line.value)
	}
	for _, problem := range r.Problems {
		_, _ = fmt.Fprintf(w, "problem: %s\n", problem)
	}
}
