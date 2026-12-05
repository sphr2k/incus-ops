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

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/gitsource"
	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/manifest"
)

func runBootstrap(args []string, stdout, stderr io.Writer) int {
	var config gitsource.Config
	var native incusapi.Config
	flags := flag.NewFlagSet("incus-ops bootstrap", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.StringVar(&config.URL, "url", "", "HTTPS Git repository URL")
	flags.StringVar(&config.Ref, "ref", "", "Full Git ref or SHA-1 commit ID")
	flags.StringVar(&config.Path, "path", ".", "Manifest root relative to the repository")
	flags.StringVar(&config.TokenFile, "token-file", "", "Absolute path to the read-only Git token")
	flags.StringVar(&config.CAFile, "ca-file", "", "Absolute path to the Git server CA bundle")
	prepare := flags.Bool("prepare", false, "Create or verify the declared Project and pools before starting a writer")
	revision := flags.String("revision", "", "Exact verified Git revision required for preparation")
	controllerID := flags.String("controller-id", "", "Stable private UUID of the future reconciler")
	flags.StringVar(&native.Endpoint, "endpoint", "", "Private Incus HTTPS endpoint")
	serverCert := flags.String("server-cert", "", "Pinned server certificate file")
	clientCert := flags.String("client-cert", "", "Authorized operator certificate file")
	clientKey := flags.String("client-key", "", "Private operator key file")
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
	if err != nil || desired.Project == nil || desired.Management == nil {
		_, _ = fmt.Fprintln(stderr, "bootstrap requires one Project and one ManagementDeployment in the verified snapshot")
		return 1
	}
	_, _ = fmt.Fprintf(stdout, "Validated bootstrap plan for revision %s with project %s, management deployment %s and %d managed pools\n",
		result.Snapshot.Revision, desired.Project.Metadata.Name, desired.Management.Metadata.Name, len(desired.StoragePools))
	if !*prepare {
		return 0
	}
	owner, err := uuid.Parse(*controllerID)
	if *revision != result.Snapshot.Revision || owner == uuid.Nil || err != nil || native.Endpoint == "" {
		_, _ = fmt.Fprintln(stderr, "bootstrap preparation requires the exact Git revision, Incus endpoint and controller UUID")
		return 2
	}
	for _, file := range []struct {
		path   string
		target *string
	}{
		{*serverCert, &native.ServerCertPEM},
		{*clientCert, &native.ClientCertPEM},
		{*clientKey, &native.ClientKeyPEM},
	} {
		data, err := readBootstrapTLS(file.path, file.target == &native.ClientKeyPEM)
		if err != nil {
			_, _ = fmt.Fprintln(stderr, err)
			return 1
		}
		*file.target = string(data)
		clear(data)
	}
	native.Project = desired.Project.Metadata.Name
	guard := func() error {
		current, err := source.Poll(ctx)
		if err != nil || current.Snapshot.Revision != *revision {
			return errors.New("bootstrap source revision lost authority")
		}
		return nil
	}
	if err := prepareBootstrapBase(ctx, native, desired, owner, guard); err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	_, _ = fmt.Fprintln(stdout, "Prepared the declared Project and pools; management deployment is pending")
	return 0
}

func readBootstrapTLS(path string, private bool) ([]byte, error) {
	const limit = 64 << 10
	invalid := errors.New("bootstrap requires bounded TLS files with private key permissions")
	if !filepath.IsAbs(path) {
		return nil, invalid
	}
	expected, err := os.Lstat(path)
	if err != nil || !expected.Mode().IsRegular() {
		return nil, invalid
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, invalid
	}
	defer func() { _ = file.Close() }()
	actual, err := file.Stat()
	if err != nil || !os.SameFile(expected, actual) || (private && actual.Mode().Perm()&0o077 != 0) {
		return nil, invalid
	}
	raw, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || len(raw) == 0 || len(raw) > limit {
		clear(raw)
		return nil, invalid
	}
	return raw, nil
}

func prepareBootstrapBase(ctx context.Context, config incusapi.Config, set manifest.Set, owner uuid.UUID, verified func() error) error {
	client, err := incusapi.Connect(ctx, config)
	if err != nil {
		return errors.New("could not connect to the pinned Incus server")
	}
	defer client.Close()
	writer, err := incusapi.NewWriter(client)
	if err != nil {
		return err
	}
	guard := func() error {
		if err := verified(); err != nil {
			return err
		}
		_, err := client.GetProject(ctx)
		if api.StatusErrorCheck(err, 404) {
			return nil
		}
		if err != nil {
			return errors.New("cannot establish Project state before bootstrap")
		}
		_, _, err = client.GetInstance(ctx, "ops-reconcile")
		if !api.StatusErrorCheck(err, 404) {
			return errors.New("bootstrap preparation requires the reconciler to be absent")
		}
		return nil
	}
	if err := guard(); err != nil {
		return err
	}
	project := set.Project
	put := api.ProjectPut{Description: project.Spec.Incus.Description, Config: project.Spec.Incus.Config}
	if err := writer.EnsureManagedProject(ctx, project.Metadata.Name, owner, put, guard); err != nil {
		return err
	}
	for _, pool := range set.StoragePools {
		if _, err := writer.EnsureManagedPool(ctx, pool.Metadata.Name, pool.Spec.Incus.Driver, owner, nil, guard); err != nil {
			return err
		}
	}
	return nil
}
