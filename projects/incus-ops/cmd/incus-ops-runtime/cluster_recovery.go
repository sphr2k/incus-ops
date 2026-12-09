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
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/sphr2k/incus-ops/internal/engine"
	"github.com/sphr2k/incus-ops/internal/manifest"
)

func runClusterRecovery(args []string, stdout, stderr io.Writer) int {
	var cfg engine.Config
	var members []manifest.MemberEnrollment
	fs := flag.NewFlagSet("reconcile recover-cluster", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&cfg.Incus.Endpoint, "endpoint", "", "Pinned Incus HTTPS endpoint")
	fs.StringVar(&cfg.Incus.Project, "project", "", "Journal-bound Incus project")
	fs.StringVar(&cfg.Git.URL, "url", "", "Journal-bound Git URL (not fetched)")
	fs.StringVar(&cfg.Git.Ref, "ref", "", "Journal-bound Git ref")
	fs.StringVar(&cfg.Git.Path, "path", "", "Journal-bound manifest path")
	fs.StringVar(&cfg.JournalPath, "journal", "", "Existing cluster journal path")
	controller := fs.String("controller-id", "", "Journal-bound controller UUID")
	server := fs.String("server-cert", "", "Pinned server certificate file")
	cert := fs.String("client-cert", "", "Client certificate file")
	key := fs.String("client-key", "", "Client private key file")
	fs.Func("enrollment", "Member name and enrollment UUID as name=uuid (repeatable)", func(value string) error {
		name, raw, ok := strings.Cut(value, "=")
		id, err := uuid.Parse(raw)
		if !ok || name == "" || err != nil || id == uuid.Nil {
			return errors.New("expected enrollment as name=uuid")
		}
		members = append(members, manifest.MemberEnrollment{Name: name, ID: id})
		return nil
	})
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	id, err := uuid.Parse(*controller)
	if err != nil || id == uuid.Nil || fs.NArg() != 0 || cfg.Incus.Endpoint == "" || cfg.Incus.Project == "" || cfg.Git.URL == "" || cfg.Git.Ref == "" || cfg.Git.Path == "" || len(members) == 0 || !filepath.IsAbs(cfg.JournalPath) {
		_, _ = fmt.Fprintln(stderr, "recovery requires the existing journal binding, endpoint, and explicit enrollment")
		return 2
	}
	cfg.ControllerID = id
	for _, input := range []struct {
		path   string
		target *string
	}{{*server, &cfg.Incus.ServerCertPEM}, {*cert, &cfg.Incus.ClientCertPEM}, {*key, &cfg.Incus.ClientKeyPEM}} {
		if !filepath.IsAbs(input.path) {
			_, _ = fmt.Fprintln(stderr, "recovery requires absolute TLS file paths")
			return 2
		}
		data, err := os.ReadFile(input.path)
		if err != nil {
			_, _ = fmt.Fprintln(stderr, "recovery could not read TLS files")
			return 1
		}
		*input.target = string(data)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if err := engine.RecoverClusterJournal(ctx, cfg, members); err != nil {
		_, _ = fmt.Fprintln(stderr, "cluster create recovery did not complete")
		return 1
	}
	_, _ = fmt.Fprintln(stdout, "Cluster create recovery pass completed")
	return 0
}
