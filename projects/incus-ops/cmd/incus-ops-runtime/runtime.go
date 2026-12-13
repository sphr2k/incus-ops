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

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/bootstrap"
	"github.com/sphr2k/incus-ops/internal/brokercontrol"
	"github.com/sphr2k/incus-ops/internal/engine"
	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/initartifact"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/logging"
	"github.com/sphr2k/incus-ops/internal/management"
	"github.com/sphr2k/incus-ops/internal/reconcile"
	"github.com/sphr2k/incus-ops/internal/telemetry"
)

func runReconcile(args []string, stdout, stderr io.Writer) int {
	var cfg engine.Config
	var control tcpControlFlags
	flags := flag.NewFlagSet("incus-ops reconcile run", flag.ContinueOnError)
	flags.SetOutput(stderr)
	control.registerClient(flags)
	controlBroker := flags.String("control-broker", "", "Resolve pinned control from the owned broker through Incus")
	incusMetrics := flags.Bool("incus-metrics", false, "Serve project metrics on the dedicated consumer socket")
	metricsAddress := flags.String("metrics-listen", "", "Private IP and port for optional Prometheus metrics")
	logLevel := flags.String("log-level", "", logging.FlagUsage)
	flags.StringVar(&cfg.Incus.Endpoint, "endpoint", "", "Incus HTTPS origin")
	flags.StringVar(&cfg.Incus.Project, "project", "", "Incus project")
	flags.StringVar(&cfg.Incus.ClusterMember, "cluster-member", "", "Opt in to single-member reconciliation on this cluster member; the endpoint may be any member of its cluster")
	clusterConfig := flags.String("cluster-config", "", "Absolute path of the JSON member enrollment file for cluster mode")
	serverCert := flags.String("server-cert", "", "Pinned server certificate file")
	clientCert := flags.String("client-cert", "", "Incus client certificate file")
	clientKey := flags.String("client-key", "", "Incus client private key file")
	// Pools belong to OpenTofu; the flag is accepted and ignored so that an
	// existing entrypoint keeps starting.
	flags.Func("approve-pool-adoption", "Deprecated and ignored", func(string) error { return nil })
	flags.Func("pool", "Observed storage pool (repeatable)", func(value string) error {
		cfg.Observer.Pools = append(cfg.Observer.Pools, value)
		return nil
	})
	flags.StringVar(&cfg.DiskWorker.Fingerprint, "disk-worker-fingerprint", "", "Native fingerprint of the pinned local release OCI image")
	flags.StringVar(&cfg.DiskWorker.Pool, "disk-worker-pool", "", "Observed pool for the worker's temporary root volume")
	flags.StringVar(&cfg.DiskWorker.Network, "disk-worker-network", "", "Managed egress network for the disk preparation worker")
	flags.Func("disk-allowed-origin", "HTTPS origin allowed for disk downloads (repeatable)", func(value string) error {
		cfg.DiskWorker.Origins = append(cfg.DiskWorker.Origins, value)
		return nil
	})
	// Roles started before the credential cutover still carry these
	// arguments. They are accepted and ignored: the reconciler resolves
	// registry credentials and certificate material itself.
	var retired string
	flags.StringVar(&retired, "registry-socket-dir", "", "Ignored; registry credentials are resolved by the reconciler")
	flags.StringVar(&retired, "cert-export-dir", "", "Ignored; certificate material is pushed to the broker")
	flags.StringVar(&cfg.PrivateRegistry.Fingerprint, "oci-worker-fingerprint", "", "Native fingerprint of the pinned local release OCI image")
	flags.StringVar(&cfg.PrivateRegistry.Pool, "oci-worker-pool", "", "Observed pool for the OCI conversion worker's temporary root volume")
	flags.Func("registry-token-endpoint", "Exact HTTPS token endpoint allowed for registry auth (repeatable)", func(value string) error {
		cfg.PrivateRegistry.Network.TokenEndpoints = append(cfg.PrivateRegistry.Network.TokenEndpoints, value)
		return nil
	})
	flags.Func("registry-blob-origin", "HTTPS origin allowed for credential-free blob redirects (repeatable)", func(value string) error {
		cfg.PrivateRegistry.Network.BlobOrigins = append(cfg.PrivateRegistry.Network.BlobOrigins, value)
		return nil
	})
	flags.StringVar(&cfg.Git.URL, "url", "", "HTTPS Git repository URL")
	flags.StringVar(&cfg.Git.Ref, "ref", "", "Full Git ref or SHA-1 commit ID")
	flags.StringVar(&cfg.Git.Path, "path", ".", "Manifest directory relative to the repository root")
	flags.StringVar(&cfg.Git.TokenFile, "token-file", "", "Read-only HTTPS token file")
	flags.StringVar(&cfg.Git.CAFile, "ca-file", "", "PEM CA bundle for the Git server")
	flags.DurationVar(&cfg.PollInterval, "poll-interval", 0, "Git polling interval")
	flags.StringVar(&cfg.JournalPath, "journal", "", "Path to the persistent operation journal")
	legacyControlDir := flags.String("control-dir", "", "Legacy broker control during a fenced transport handoff")
	flags.StringVar(&cfg.CredentialsDir, "credentials-dir", "", "Reconciler-private read-only credential root for every provider credential; required with a broker")
	flags.StringVar(&cfg.Certificates.StorageDir, "cert-storage-dir", "", "Private retained ACME certificate storage directory")
	flags.StringVar(&cfg.Certificates.ACMECA, "acme-ca", "", "Optional ACME directory URL override (defaults to Let's Encrypt)")
	flags.StringVar(&cfg.Certificates.ACMEEmail, "acme-email", "", "Optional ACME account contact email")
	flags.StringVar(&cfg.Launch.Pool, "launch-pool", "", "Pool with bootstrap-managed launch volumes")
	flags.StringVar(&cfg.Launch.Wrapper, "wrapper-volume", "", "Versioned executable wrapper volume")
	flags.StringVar(&cfg.Launch.Contracts, "contract-volume", "", "Volume for immutable workload contracts")
	flags.StringVar(&cfg.Launch.Sockets, "socket-volume", "", "Broker socket volume")
	flags.StringVar(&cfg.Launch.ContractDir, "contract-dir", "", "Writable local mount of the contract volume")
	policyEpoch := flags.String("policy-epoch", "", "Broker policy epoch UUID")
	controllerID := flags.String("controller-id", "", "Stable private UUID for this reconciler")
	bootstrapDir := flags.String("bootstrap-state-dir", "", "Management handoff volume")
	upgradeWorker := flags.Bool("management-upgrade-worker", false, "Internal managed image handoff process")
	bootstrapRevision := flags.String("bootstrap-revision", "", "Initial Git revision authorized for management handoff")
	flags.StringVar(&cfg.ManagementIdentity, "management-identity", "", "Bootstrap management configuration digest")
	flags.BoolVar(&cfg.InitializeJournal, "initialize-journal", false, "Create a new journal on first start")
	flags.BoolVar(&cfg.Apply, "apply", false, "Enable native Incus mutations")
	flags.BoolVar(&cfg.AllowPower, "allow-power", false, "Enable power changes in a trusted single-writer project")
	flags.BoolVar(&cfg.PlanAdoption, "plan-adoption", false, "Review adoption candidates with regular apply paused")
	flags.Func("approve-adoption", "Approve the exact AdoptionApproval digest from status (repeatable)", func(value string) error {
		digest, err := journal.ParseDigest(value)
		if err != nil {
			return err
		}
		cfg.AdoptionApprovals = append(cfg.AdoptionApprovals, digest)
		return nil
	})
	flags.BoolVar(&cfg.PlanJournalRecovery, "plan-journal-recovery", false, "Review journal ownership recovery with regular apply paused")
	flags.Func("approve-journal-recovery", "Approve the exact JournalRecoveryApproval digest from status (repeatable)", func(value string) error {
		digest, err := journal.ParseDigest(value)
		if err != nil {
			return err
		}
		cfg.JournalRecoveryApprovals = append(cfg.JournalRecoveryApprovals, digest)
		return nil
	})
	flags.Func("approve-rebuild", "Approve the exact RebuildApproval digest from status (repeatable)", func(value string) error {
		digest, err := journal.ParseDigest(value)
		if err != nil {
			return err
		}
		cfg.RebuildApprovals = append(cfg.RebuildApprovals, digest)
		return nil
	})
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if err := telemetry.ValidateAddress(*metricsAddress); err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 2
	}
	level, err := logging.Level("-log-level", *logLevel, os.Getenv)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 2
	}
	cfg.Logger = logging.New(stderr, level)
	defer func() { _ = cfg.Logger.Sync() }()
	if cfg.Apply && (cfg.PlanAdoption || len(cfg.AdoptionApprovals) != 0) {
		_, _ = fmt.Fprintln(stderr, "adoption requires regular apply to be paused")
		return 2
	}
	if cfg.Apply && (cfg.PlanJournalRecovery || len(cfg.JournalRecoveryApprovals) != 0) {
		_, _ = fmt.Fprintln(stderr, "journal recovery requires regular apply to be paused")
		return 2
	}
	if (cfg.PlanAdoption || len(cfg.AdoptionApprovals) != 0) &&
		(cfg.PlanJournalRecovery || len(cfg.JournalRecoveryApprovals) != 0) {
		_, _ = fmt.Fprintln(stderr, "journal recovery and adoption are mutually exclusive")
		return 2
	}
	id, err := uuid.Parse(*controllerID)
	if flags.NArg() != 0 || err != nil || id == uuid.Nil || cfg.JournalPath == "" || cfg.Git.URL == "" || cfg.Git.Ref == "" ||
		cfg.Incus.Endpoint == "" || cfg.Incus.Project == "" || *serverCert == "" || *clientCert == "" || *clientKey == "" {
		_, _ = fmt.Fprintln(stderr, "reconcile run requires an endpoint, project, Git source, journal, controller ID and TLS files")
		return 2
	}
	cfg.ControllerID = id
	if *clusterConfig != "" {
		cfg.Cluster, err = readClusterConfig(*clusterConfig, id)
		if err != nil {
			_, _ = fmt.Fprintln(stderr, err)
			return 2
		}
	}
	if *controlBroker == "" {
		cfg.BrokerPolicy.TCPClient, err = control.client()
		if err != nil {
			_, _ = fmt.Fprintln(stderr, err)
			return 2
		}
	}
	if cfg.BrokerPolicy.TCPClient != nil {
		defer cfg.BrokerPolicy.TCPClient.Close()
		if !cfg.Apply || cfg.BrokerPolicy.TCPClient.Scope().Deployment != cfg.ControllerID {
			_, _ = fmt.Fprintln(stderr, "TCP broker control requires apply mode and a matching deployment/controller ID")
			return 2
		}
	}
	if *policyEpoch != "" || *legacyControlDir != "" || cfg.BrokerPolicy.TCPClient != nil || *controlBroker != "" {
		cfg.BrokerPolicy.Epoch, err = uuid.Parse(*policyEpoch)
		if err != nil || cfg.BrokerPolicy.Epoch == uuid.Nil {
			_, _ = fmt.Fprintln(stderr, "broker policy configuration requires an epoch UUID")
			return 2
		}
		if *legacyControlDir != "" {
			if !*upgradeWorker || *controlBroker != "" || cfg.BrokerPolicy.TCPClient != nil || !filepath.IsAbs(*legacyControlDir) {
				_, _ = fmt.Fprintln(stderr, "legacy Unix broker control is confined to the management handoff worker")
				return 2
			}
		} else if *controlBroker == "" && cfg.BrokerPolicy.TCPClient == nil {
			_, _ = fmt.Fprintln(stderr, "broker policy configuration requires TCP control")
			return 2
		}
	}
	for _, file := range []struct {
		path   string
		target *string
	}{
		{*serverCert, &cfg.Incus.ServerCertPEM},
		{*clientCert, &cfg.Incus.ClientCertPEM},
		{*clientKey, &cfg.Incus.ClientKeyPEM},
	} {
		data, err := os.ReadFile(file.path)
		if err != nil {
			_, _ = fmt.Fprintln(stderr, "reconcile run could not read TLS files")
			return 1
		}
		*file.target = string(data)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	var managedScope brokercontrol.Scope
	if *controlBroker != "" {
		if !cfg.Apply || bootstrap.ValidateHandoff(*bootstrapDir, *bootstrapRevision, cfg.ManagementIdentity) != nil {
			_, _ = fmt.Fprintln(stderr, "managed broker control requires bootstrap runtime configuration")
			return 2
		}
		managedScope, err = control.managedScope(cfg)
		if err != nil {
			_, _ = fmt.Fprintln(stderr, err)
			return 2
		}
		if !*upgradeWorker {
			cfg.BrokerPolicy.TCPClient, err = control.managedClient(ctx, cfg, *controlBroker, managedScope, true)
			if err != nil {
				_, _ = fmt.Fprintln(stderr, err)
				return 1
			}
			defer cfg.BrokerPolicy.TCPClient.Close()
		}
	}
	if *bootstrapDir != "" || *bootstrapRevision != "" || cfg.ManagementIdentity != "" {
		if !cfg.Apply || bootstrap.ValidateHandoff(*bootstrapDir, *bootstrapRevision, cfg.ManagementIdentity) != nil {
			_, _ = fmt.Fprintln(stderr, "management handoff requires apply mode and a valid state directory, revision and identity")
			return 2
		}
		cfg.ManagementDir, cfg.BootstrapRevision = *bootstrapDir, *bootstrapRevision
		if cfg.Launch.Enabled() {
			binary, err := initartifact.Read()
			if err != nil {
				_, _ = fmt.Fprintln(stderr, err)
				return 1
			}
			cfg.Launch.Init = map[string]*reconcile.InitPayload{reconcile.LocalArchitecture(): {Owner: cfg.ControllerID, Binary: binary}}
		}
		if *upgradeWorker {
			w, closeWriter, err := connectUpgradeWriter(ctx, cfg.Incus, cfg.Cluster)
			if err == nil {
				defer closeWriter()
				upgrade := management.Coordinator{Writer: w, Dir: *bootstrapDir, Owner: cfg.ControllerID,
					Bootstrap: *bootstrapRevision, Identity: cfg.ManagementIdentity,
					CheckClusterConfig: engine.ClusterConfigCheck(cfg.ControllerID)}
				scope := managedScope
				if cfg.BrokerPolicy.TCPClient != nil {
					scope = cfg.BrokerPolicy.TCPClient.Scope()
				}
				openControl := func(ctx context.Context) (*brokercontrol.Client, error) {
					if *controlBroker != "" {
						return control.managedClient(ctx, cfg, *controlBroker, scope, false)
					}
					if cfg.BrokerPolicy.TCPClient != nil {
						return cfg.BrokerPolicy.TCPClient, nil
					}
					if *legacyControlDir == "" {
						return nil, errors.New("management handoff requires broker control")
					}
					return brokercontrol.NewClient(filepath.Join(*legacyControlDir, brokercontrol.SocketName))
				}
				err = upgrade.RunWorker(ctx, scope, cfg.BrokerPolicy.Epoch, openControl, stdout)
			}
			if err != nil {
				_, _ = fmt.Fprintln(stderr, "management upgrade worker could not resume")
				return 1
			}
			return 0
		}
		if err := management.MayOpenJournal(*bootstrapDir, cfg.ControllerID, cfg.ManagementIdentity); err != nil {
			_, _ = fmt.Fprintln(stderr, err)
			return 1
		}
		cfg.Git.Project = cfg.Incus.Project
		cfg.Git.AcceptedRevision = *bootstrapRevision
		if _, err := os.Lstat(cfg.JournalPath); err == nil {
			cfg.InitializeJournal = false
		} else if !errors.Is(err, os.ErrNotExist) || bootstrap.PreparationRecorded(*bootstrapDir) {
			_, _ = fmt.Fprintln(stderr, "cannot initialize a missing or unreadable journal after management readiness")
			return 1
		}
	}
	if *upgradeWorker {
		_, _ = fmt.Fprintln(stderr, "management upgrade worker requires bootstrap runtime configuration")
		return 2
	}
	if *metricsAddress != "" || *incusMetrics {
		cfg.Metrics = telemetry.NewReconcile()
	}
	runtime, err := engine.New(ctx, cfg)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	if cfg.ManagementIdentity != "" {
		err := bootstrap.AwaitHandoff(ctx, *bootstrapDir, *bootstrapRevision, cfg.ManagementIdentity,
			func() error { return runtime.PrepareBootstrap(ctx, *bootstrapRevision) })
		if err == nil {
			err = runtime.ResumeManagement(ctx)
		}
		if err != nil {
			_ = runtime.Close()
			_, _ = fmt.Fprintln(stderr, err)
			return 1
		}
	}
	if *metricsAddress != "" {
		defer telemetry.Start(ctx, *metricsAddress, cfg.Metrics.Handler(), stderr)()
	}
	stopMetrics := func() {}
	if *incusMetrics {
		stopMetrics = runtime.ServeIncusMetrics(ctx, stderr)
	}
	runErr := runtime.Run(ctx, stdout)
	stopMetrics()
	closeErr := runtime.Close()
	if runErr != nil || closeErr != nil {
		_, _ = fmt.Fprintln(stderr, "reconcile runtime stopped with an error")
		return 1
	}
	return 0
}

// readClusterConfig loads the member enrollment. Every broker's deployment
// is the controller ID.
// connectUpgradeWriter keeps the worker on the verified management member.
// An enrolled deployment needs cluster inventory semantics, even though its
// handoff worker only writes to one member.
func connectUpgradeWriter(ctx context.Context, cfg incusapi.Config, cluster *engine.ClusterConfig) (*incusapi.Writer, func(), error) {
	if cluster != nil {
		cfg.ClusterMember = ""
		native, err := incusapi.ConnectCluster(ctx, cfg, cluster.Enrollments())
		if err != nil {
			return nil, nil, err
		}
		writer, err := native.ForMember(ctx, cluster.StandaloneMember)
		if err != nil {
			native.Close()
			return nil, nil, err
		}
		return writer, native.Close, nil
	}
	client, err := incusapi.Connect(ctx, cfg)
	if err != nil {
		return nil, nil, err
	}
	writer, err := incusapi.NewWriter(client)
	if err != nil {
		client.Close()
		return nil, nil, err
	}
	return writer, client.Close, nil
}

func readClusterConfig(path string, controller uuid.UUID) (*engine.ClusterConfig, error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("cluster config requires an absolute path")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, errors.New("cannot read the cluster config")
	}
	defer func() { _ = file.Close() }()
	return engine.ParseClusterConfig(file, controller)
}
