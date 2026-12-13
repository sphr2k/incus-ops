package engine

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	cosi "github.com/cosi-project/runtime/pkg/controller/runtime"
	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/sphr2k/incus-ops/internal/brokercontrol"
	"github.com/sphr2k/incus-ops/internal/certs"
	"github.com/sphr2k/incus-ops/internal/controlapi"
	"github.com/sphr2k/incus-ops/internal/deploymentstatus"
	"github.com/sphr2k/incus-ops/internal/gitsource"
	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/instancedns"
	"github.com/sphr2k/incus-ops/internal/journal"

	"github.com/sphr2k/incus-ops/internal/management"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/material"
	"github.com/sphr2k/incus-ops/internal/observer"
	"github.com/sphr2k/incus-ops/internal/reconcile"
	"github.com/sphr2k/incus-ops/internal/telemetry"
)

type Config struct {
	ManagementIdentity string
	ManagementDir      string
	BootstrapRevision  string
	Incus              incusapi.Config
	Git                gitsource.Config
	Observer           observer.Options
	BrokerPolicy       BrokerPolicyConfig
	CredentialsDir     string
	Certificates       CertificateConfig
	Launch             reconcile.LaunchConfig
	JournalPath        string
	ControllerID       uuid.UUID
	// Cluster enrolls members for cluster mode. Nil keeps the standalone
	// journal and runtime unchanged.
	Cluster                  *ClusterConfig
	PollInterval             time.Duration
	InitializeJournal        bool
	Apply                    bool
	AllowPower               bool
	DiskWorker               incusapi.DiskWorkerConfig
	PrivateRegistry          PrivateRegistryConfig
	RebuildApprovals         []journal.Digest
	PlanAdoption             bool
	AdoptionApprovals        []journal.Digest
	PlanJournalRecovery      bool
	JournalRecoveryApprovals []journal.Digest
	Metrics                  *telemetry.Reconcile
	// Logger receives controller warnings and errors. It is a process
	// setting and never part of the management identity; nil discards.
	Logger *zap.Logger
}

type Runtime struct {
	allowPower bool
	st         state.State
	engine     *cosi.Runtime
	// client reads the whole project: the standalone or single-member
	// client, or the cluster's endpoint, which cluster owns.
	client     *incusapi.Client
	cluster    *incusapi.Cluster
	git        *gitsource.Source
	source     *sourceController
	management *managementLifecycle
	store      *journal.Journal
	broker     *brokercontrol.Client
	// brokers are the brokers of the other enrolled members.
	brokers *memberBrokers
	launch  *reconcile.LaunchVolumes
	metrics *telemetry.Reconcile
	status  *statusPublisher
	// authority resolves every provider credential inside the reconciler.
	authority *material.Authority
	trigger   *sourceTrigger
	events    *controlapi.Hub
	// controlStateDir is the reconciler-private persistent directory that
	// holds the control API server key.
	controlStateDir string
}

func New(ctx context.Context, cfg Config) (*Runtime, error) {
	if cfg.Cluster != nil {
		// A reconciler that runs member brokers learns their pins
		// itself; otherwise the operator's pins are required.
		validate := cfg.Cluster.Validate
		if cfg.memberBrokers() {
			validate = cfg.Cluster.ValidateMemberBrokers
		}
		if err := validate(cfg.ControllerID); err != nil {
			return nil, fmt.Errorf("invalid cluster enrollment: %w", err)
		}
		// A connection scoped to one member hides the other members.
		if cfg.Incus.ClusterMember != "" || (cfg.Git.ClusterMembers != nil && !slices.Equal(cfg.Git.ClusterMembers, cfg.Cluster.MemberNames())) {
			return nil, errors.New("cluster enrollment excludes a single-member scope and other member lists")
		}
		// The original broker keeps its enrollment identity.
		if client := cfg.BrokerPolicy.TCPClient; client != nil && client.Scope().Member != cfg.Cluster.PrimaryEnrollment() {
			return nil, errors.New("broker control member must be the enrollment of the standalone member")
		}
		// The original broker keeps the policy epoch it has; an epoch in its
		// enrollment must be that one.
		if original := cfg.Cluster.member(cfg.Cluster.StandaloneMember); original != nil && cfg.BrokerPolicy.enabled() &&
			original.Broker.Epoch != uuid.Nil && original.Broker.Epoch != cfg.BrokerPolicy.Epoch {
			return nil, errors.New("standalone member's broker epoch differs from the policy epoch")
		}
		cfg.Git.ClusterMembers = cfg.Cluster.MemberNames()
		// Adoption and journal recovery plan across the whole graph with one
		// writer; they do not route by member yet.
		if cfg.PlanAdoption || len(cfg.AdoptionApprovals) > 0 || cfg.PlanJournalRecovery || len(cfg.JournalRecoveryApprovals) > 0 {
			return nil, errClusterDispatcherUnavailable
		}
		// The broker client, launch volumes, image workers, certificates and
		// the management handoff all belong to the member that inherited
		// the standalone deployment.
		if cfg.Cluster.StandaloneMember == "" && (cfg.BrokerPolicy.enabled() || cfg.Launch.Enabled() || cfg.DiskWorker.Enabled() ||
			cfg.PrivateRegistry.enabled() || cfg.Certificates.Enabled() || cfg.ManagementDir != "") {
			return nil, errors.New("cluster management features require the standalone member")
		}
	}
	// Without an enrollment there is no cluster mode, so nothing routes by
	// member.
	if cfg.Git.ClusterMembers != nil && cfg.Cluster == nil {
		return nil, errClusterDispatcherUnavailable
	}
	if cfg.JournalPath == "" || cfg.ControllerID == uuid.Nil || cfg.PollInterval < 0 ||
		(cfg.Git.Project != "" && cfg.Git.Project != cfg.Incus.Project) || (cfg.AllowPower && !cfg.Apply) ||
		(len(cfg.RebuildApprovals) > 0 && !cfg.AllowPower) ||
		((cfg.PlanAdoption || len(cfg.AdoptionApprovals) > 0) && cfg.Apply) ||
		((cfg.PlanJournalRecovery || len(cfg.JournalRecoveryApprovals) > 0) && cfg.Apply) ||
		((cfg.PlanAdoption || len(cfg.AdoptionApprovals) > 0) &&
			(cfg.PlanJournalRecovery || len(cfg.JournalRecoveryApprovals) > 0)) ||
		(cfg.BrokerPolicy.enabled() && !cfg.BrokerPolicy.valid()) ||
		(cfg.BrokerPolicy.enabled() && cfg.Apply && !filepath.IsAbs(cfg.CredentialsDir)) ||
		(cfg.PrivateRegistry.enabled() && (!cfg.Apply || !cfg.PrivateRegistry.valid() || !cfg.BrokerPolicy.enabled() ||
			!slices.Contains(cfg.Observer.Pools, cfg.PrivateRegistry.Pool))) ||
		(cfg.DiskWorker.Enabled() && (!cfg.Apply || !cfg.DiskWorker.Valid() || !slices.Contains(cfg.Observer.Pools, cfg.DiskWorker.Pool))) ||
		(cfg.Launch.Enabled() && (!cfg.Apply || !cfg.BrokerPolicy.enabled() || !slices.Contains(cfg.Observer.Pools, cfg.Launch.Pool))) {
		return nil, errors.New("invalid reconcile runtime configuration")
	}
	if cfg.PollInterval == 0 {
		cfg.PollInterval = time.Minute
		if cfg.ManagementDir != "" {
			cfg.PollInterval = 15 * time.Second
		}
	}
	cfg.Git.Project = cfg.Incus.Project
	binding, err := journalBinding(cfg)
	if err != nil {
		return nil, err
	}
	result := &Runtime{metrics: cfg.Metrics, allowPower: cfg.AllowPower}
	if err := result.setup(ctx, cfg, binding); err != nil {
		_ = result.Close()
		return nil, err
	}
	return result, nil
}

// memberBrokers reports whether the reconciler runs a broker on every
// enrolled member besides the original one: in cluster mode with apply, a
// broker and launch volumes of its own, the management identity that marks
// what it creates, and the retained certificate storage that keeps its
// broker control key (ADR-042).
func (cfg Config) memberBrokers() bool {
	return cfg.Cluster != nil && cfg.Cluster.StandaloneMember != "" && cfg.Apply && cfg.Certificates.Enabled() &&
		cfg.BrokerPolicy.enabled() && cfg.Launch.Enabled() && cfg.ManagementIdentity != ""
}

// journalBinding returns the version 1 binding to the pinned server key.
// The runtime binds the journal to the cluster ID instead and uses this
// binding only to verify a journal before migrating it.
func journalBinding(cfg Config) (journal.Binding, error) {
	server, err := incusapi.ServerIdentity(cfg.Incus.ServerCertPEM)
	if err != nil {
		return journal.Binding{}, err
	}
	source := strings.Join([]string{cfg.Git.URL, cfg.Git.Ref, cfg.Git.Path, cfg.Incus.Project}, "\x00")
	return journal.Binding{
		Controller: cfg.ControllerID,
		Server:     server,
		Source:     uuid.NewSHA1(uuid.NameSpaceURL, []byte(source)),
	}, nil
}

const (
	incusConnectWindow = 2 * time.Minute
	incusConnectPause  = 3 * time.Second
)

// connectIncus retries while the role's network comes up. A fresh instance
// may reach the API only after its port and routes are ready. A wrong member
// scope never becomes right, so it fails at once.
func connectIncus[T any](ctx context.Context, connect func() (T, error), window, pause time.Duration) (T, error) {
	var none T
	deadline := time.Now().Add(window)
	for {
		client, err := connect()
		if err == nil {
			return client, nil
		}
		if errors.Is(err, incusapi.ErrClusterMember) || !time.Now().Add(pause).Before(deadline) {
			return none, err
		}
		select {
		case <-ctx.Done():
			return none, errors.Join(err, ctx.Err())
		case <-time.After(pause):
		}
	}
}

// connect opens the runtime's Incus access. Standalone and single-member
// runtimes get one client and its writer. In cluster mode the client is the
// unscoped endpoint for project-wide reads, the members route node work, and
// the writer is the original member's for project-wide objects and the
// management roles, or nil without an original member.
func (r *Runtime) connect(ctx context.Context, cfg Config) (*incusapi.Writer, *memberDispatch, *observer.Controller, error) {
	cfg.Observer.Metrics = cfg.Metrics
	if cfg.Cluster == nil {
		var err error
		r.client, err = connectIncus(ctx, func() (*incusapi.Client, error) { return incusapi.Connect(ctx, cfg.Incus) },
			incusConnectWindow, incusConnectPause)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("could not connect to the pinned Incus server: %w", err)
		}
		w, err := incusapi.NewWriter(r.client)
		if err != nil {
			return nil, nil, nil, err
		}
		if err := w.CheckMemberInventory(ctx, cfg.Observer.Pools); err != nil {
			return nil, nil, nil, err
		}
		o, err := observer.New(r.client, cfg.Observer)
		return w, nil, o, err
	}
	// The original member's checks are retried with the connection while
	// the network comes up; no other member's failure stops startup.
	var members *memberDispatch
	var err error
	r.cluster, err = connectIncus(ctx, func() (*incusapi.Cluster, error) {
		cluster, err := incusapi.ConnectCluster(ctx, cfg.Incus, cfg.Cluster.Enrollments())
		if err != nil {
			return nil, err
		}
		dispatch := newMemberDispatch(cluster, cfg.Cluster)
		if err := dispatch.check(ctx); err != nil {
			cluster.Close()
			return nil, err
		}
		members = dispatch
		return cluster, nil
	}, incusConnectWindow, incusConnectPause)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("could not connect to the pinned Incus cluster: %w", err)
	}
	r.client = r.cluster.Endpoint()
	var w *incusapi.Writer
	if members.original.ID != uuid.Nil {
		if w, _, err = members.writer(ctx, members.original.ID.String()); err != nil {
			return nil, nil, nil, fmt.Errorf("original cluster member %s: %w", members.original.Name, err)
		}
	}
	o, err := observer.NewCluster(r.cluster, cfg.Observer)
	return w, members, o, err
}

// Discovery runs during initial Incus connection retries. Only the bound
// runtime controller can activate the resulting snapshot.
func prefetchUntilConnected(ctx context.Context, git snapshotSource, interval time.Duration) func() {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			_, _ = git.Poll(ctx)
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

func (r *Runtime) setup(ctx context.Context, cfg Config, binding journal.Binding) error {
	cachePath, err := filepath.Abs(cfg.JournalPath + ".git-snapshot")
	if err != nil {
		return err
	}
	cfg.Git.CachePath = cachePath
	cfg.Git.CacheOwner = binding.Controller.String()
	scope := &sourceController{project: cfg.Incus.Project, pools: cfg.Observer.Pools, launch: cfg.Launch}
	if cfg.Cluster != nil {
		scope.members = cfg.Cluster.Enrollments()
	}
	cfg.Git.CheckSnapshot = func(set manifest.Set) error {
		_, err := scope.compileGraph(set)
		return err
	}
	r.git, err = gitsource.New(ctx, cfg.Git)
	if err != nil {
		return err
	}
	stopPrefetch := prefetchUntilConnected(ctx, r.git, cfg.PollInterval)
	w, members, o, err := r.connect(ctx, cfg)
	stopPrefetch()
	if err != nil {
		return err
	}
	r.store, err = openBoundJournal(ctx, r.client, cfg, binding)
	if err != nil {
		return err
	}

	r.st = state.WrapCore(inmem.NewState())
	logger := cfg.Logger
	if logger == nil {
		logger = zap.NewNop()
	}
	r.engine, err = cosi.NewRuntime(r.st, logger)
	if err != nil {
		return err
	}
	q := newWorkQueue(cfg, r.st, r.store, w, members)
	options := reconcile.Options{AllowPower: cfg.AllowPower, RebuildApprovals: cfg.RebuildApprovals, Metrics: cfg.Metrics}
	// The reconciler is the material authority: it holds every provider
	// credential and resolves workload material, DNS tokens and registry
	// credentials itself. The broker holds none.
	var (
		certMgr   *certs.Manager
		authority *material.Authority
		delivery  *materialDelivery
		retention *bindingRetention
	)
	if cfg.Certificates.Enabled() && cfg.Apply {
		certMgr, err = certs.NewManager(certs.Config{
			StorageDir: cfg.Certificates.StorageDir,
			ACMECA:     cfg.Certificates.ACMECA,
			ACMEEmail:  cfg.Certificates.ACMEEmail,
			Logger:     logger.Named("certificates"),
		})
		if err != nil {
			return err
		}
	}
	if cfg.BrokerPolicy.enabled() && cfg.Apply {
		authorityConfig := material.Config{CredentialsDir: cfg.CredentialsDir, Doppler: material.NewDopplerReader()}
		if certMgr != nil {
			authorityConfig.Certs = certMgr
		}
		authority, err = material.NewAuthority(authorityConfig)
		if err != nil {
			return err
		}
		delivery = newMaterialDelivery(authority)
		if cfg.memberBrokers() {
			// Every member's broker receives material from the same
			// authority; each keeps only its own bindings resident.
			retention = newBindingRetention(authority)
			delivery = retention.delivery("original")
		}
		r.authority = authority
	}
	if cfg.PrivateRegistry.enabled() {
		options.PrivateOCI = privateOCIOptions(cfg.PrivateRegistry, r.store, q.workerWriter, cfg.ControllerID, cfg.BrokerPolicy.Epoch, authority)
	}
	if cfg.DiskWorker.Enabled() {
		options.PrepareDisk = func(ctx context.Context, image manifest.ImageSpec, authorize func(context.Context) error) (string, func(), error) {
			worker, err := q.workerWriter(ctx)
			if err != nil {
				return "", nil, err
			}
			return worker.PrepareDiskWorker(ctx, cfg.DiskWorker, cfg.ControllerID, image, authorize)
		}
		options.RemoveDiskWorker = func(ctx context.Context, image manifest.ImageSpec) {
			if worker, err := q.workerWriter(ctx); err == nil {
				worker.RemovePreparedDiskWorker(ctx, cfg.DiskWorker, cfg.ControllerID, image)
			}
		}
	}
	if err := q.buildAppliers(cfg, options); err != nil {
		return err
	}
	s := &sourceController{cacheEnabled: true, git: r.git, store: r.store, project: cfg.Incus.Project, pools: cfg.Observer.Pools, interval: cfg.PollInterval,
		metrics: cfg.Metrics, launch: cfg.Launch, managementIdentity: cfg.ManagementIdentity, ingressNetworks: r.client}
	if cfg.Cluster != nil {
		s.members = cfg.Cluster.Enrollments()
	}
	if cfg.ManagementDir != "" {
		coordinator := &management.Coordinator{Writer: w, Dir: cfg.ManagementDir, Owner: cfg.ControllerID,
			Bootstrap: cfg.BootstrapRevision, Identity: cfg.ManagementIdentity,
			CheckClusterConfig: ClusterConfigCheck(cfg.ControllerID)}
		r.management = &managementLifecycle{
			coordinator: coordinator,
			store:       r.store,
			dir:         cfg.ManagementDir,
			identity:    cfg.ManagementIdentity,
		}
		s.handoff = r.management
	}
	r.trigger, r.events, r.controlStateDir = newSourceTrigger(), controlapi.NewHub(0), filepath.Dir(cfg.JournalPath)
	s.trigger = r.trigger
	r.source = s
	if cfg.Launch.Enabled() && certMgr != nil {
		if err := seedInheritedCertificateRuns(ctx, s, r.client, certMgr); err != nil {
			return fmt.Errorf("record inherited certificate runs: %w", err)
		}
	}
	if err := r.engine.RegisterController(o); err != nil {
		return err
	}
	if err := r.engine.RegisterController(s); err != nil {
		return err
	}
	if err := r.engine.RegisterController(&healthController{st: r.st, client: r.client, owner: cfg.ControllerID}); err != nil {
		return err
	}
	if cfg.BrokerPolicy.enabled() && cfg.Apply {
		if _, err := r.store.PreparedPolicy(ctx, cfg.BrokerPolicy.Epoch); err != nil {
			return err
		}
		r.broker = cfg.BrokerPolicy.TCPClient
		stager, err := q.newApplier(q.stageGuard, options)
		if err != nil {
			return err
		}
		q.stager = stager
		if cfg.Launch.Enabled() {
			r.launch, err = reconcile.OpenLaunchVolumes(cfg.Launch)
			if err != nil {
				return err
			}
			q.launch = &boundLauncher{native: w, volumes: r.launch, rpc: r.broker,
				epoch: cfg.BrokerPolicy.Epoch, options: options, material: delivery}
		}
		if cfg.memberBrokers() {
			if err := r.startMemberBrokers(ctx, cfg, q, members, options, retention); err != nil {
				return err
			}
		}
		controller := &policyController{store: r.store, native: w, rpc: r.broker, st: r.st, epoch: cfg.BrokerPolicy.Epoch, material: delivery, members: members}
		if err := r.engine.RegisterController(controller); err != nil {
			return err
		}
		if err := r.engine.RegisterController(&dnsController{store: r.store, st: r.st, rpc: r.broker, epoch: cfg.BrokerPolicy.Epoch, authority: authority,
			newProvider: func(id, name, token string) dnsProviderClient { return instancedns.NewExternalDNS(id, name, token) },
		}); err != nil {
			return err
		}
	}
	if certMgr != nil {
		if err := r.engine.RegisterController(&certificateController{
			store:     r.store,
			st:        r.st,
			rpc:       r.broker,
			epoch:     cfg.BrokerPolicy.Epoch,
			manager:   certMgr,
			authority: authority,
			metrics:   cfg.Metrics,
		}); err != nil {
			return err
		}
	}
	if cfg.Launch.Enabled() && cfg.Apply {
		discovery := &scrapeDiscoveryController{store: r.st, project: cfg.Incus.Project,
			native: w, owner: cfg.ControllerID, pool: cfg.Launch.Pool, metrics: cfg.Metrics}
		if err := r.engine.RegisterController(discovery); err != nil {
			return err
		}
	}
	if r.management != nil && cfg.Apply {
		q.statusDirectory = filepath.Join(cfg.ManagementDir, deploymentstatus.Directory)
		r.status = &statusPublisher{runtime: r, queue: q, binding: r.store.Binding(), serverID: binding.Server,
			project: cfg.Incus.Project, epoch: cfg.BrokerPolicy.Epoch, logger: logger.Named("status")}
	}
	return r.engine.RegisterQController(q)
}

// startMemberBrokers loads the reconciler's self-signed control identity
// from the retained certificate storage and registers one broker controller
// per remote enrolled member whose approved pools include
// the launch pool. A member without one keeps holding its bound workloads.
func (r *Runtime) startMemberBrokers(ctx context.Context, cfg Config, q *workQueue, members *memberDispatch,
	options reconcile.Options, retention *bindingRetention,
) error {
	identity, err := ReconcilerControlIdentity(cfg.Certificates.StorageDir, cfg.ControllerID)
	if err != nil {
		return err
	}
	cluster := *cfg.Cluster
	cluster.Members = slices.DeleteFunc(slices.Clone(cluster.Members), func(member ClusterMember) bool {
		return !slices.Contains(member.Pools, cfg.Launch.Pool)
	})
	launch := cfg.Launch
	launch.Init, launch.ContractDir = nil, ""
	brokerConfig := memberBrokerConfig{deployment: cfg.ControllerID, identity: cfg.ManagementIdentity, launch: launch,
		localMember: cfg.Cluster.StandaloneMember, options: options}
	brokers, err := newMemberBrokers(ctx, brokerConfig, identity, &cluster, members, r.store, retention)
	if err != nil || brokers == nil {
		return err
	}
	r.brokers, q.brokers = brokers, brokers
	for _, id := range brokers.ids() {
		if err := r.engine.RegisterController(&memberBrokerController{brokers: brokers, broker: brokers.byID[id], st: r.st}); err != nil {
			return err
		}
	}
	return nil
}

// ReconcilerControlIdentity returns the reconciler's self-signed broker
// control identity (ADR-042). Its key is created once, mode 0600, and never
// leaves the reconciler; the certificate derives from it and never expires.
func ReconcilerControlIdentity(storageDir string, deployment uuid.UUID) (tls.Certificate, error) {
	dir := filepath.Join(storageDir, brokercontrol.ReconcilerKeyDirectory)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return tls.Certificate{}, fmt.Errorf("broker control key directory: %w", err)
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return tls.Certificate{}, errors.New("broker control key directory is not private")
	}
	key, err := brokercontrol.LoadOrCreateControlKey(brokercontrol.ReconcilerKeyPath(storageDir))
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("broker control key: %w", err)
	}
	identity, _, err := brokercontrol.SelfSignedIdentity(brokercontrol.ReconcilerIdentity(deployment), key)
	return identity, err
}

// PrepareBootstrap seeds the exact authorized source in the journal before the
// runtime starts. Later polls must descend from this revision.
func (r *Runtime) PrepareBootstrap(ctx context.Context, revision string) error {
	if r.source.managementIdentity == "" {
		return errManagementUnavailable
	}
	result, err := r.git.Poll(ctx)
	if err != nil || !result.Fresh || result.Snapshot.Revision != revision {
		return errors.New("reconciler could not verify the authorized bootstrap revision")
	}
	set, err := result.Snapshot.Manifests()
	if err != nil || set.Inclusion.Partial() {
		return errors.New("bootstrap requires a complete Git snapshot")
	}
	graph, err := r.source.compileGraph(set)
	if err != nil {
		return err
	}
	if err := r.source.verifyIngressNetworks(ctx, graph); err != nil {
		return err
	}
	current, err := r.source.restore(ctx)
	if err != nil {
		return err
	}
	if current.Revision.Commit == revision && current.graph != nil {
		// Journaled by an earlier attempt, which may have failed right here.
		return r.verifyProviders(ctx, current)
	}
	if current.Revision.Commit != "" {
		return errManagementUnavailable
	}
	accepted, _ := r.source.accept(ctx, current, result.Snapshot)
	if !accepted.Fresh {
		return errors.New("reconciler could not journal the authorized bootstrap revision")
	}
	return r.verifyProviders(ctx, accepted)
}

// verifyProviders proves at bootstrap that the reconciler's own credentials
// read every declared Doppler provider. The broker holds no provider
// credential and verifies none.
func (r *Runtime) verifyProviders(ctx context.Context, accepted sourceSpec) error {
	if accepted.graph == nil {
		return nil
	}
	for _, source := range accepted.graph.dopplerProviders {
		if r.authority == nil || r.authority.VerifyDoppler(ctx, source) != nil {
			return errors.New("reconciler could not verify its provider credentials")
		}
	}
	return nil
}

func (r *Runtime) Close() error {
	var result error
	if r.git != nil {
		result = r.git.Close()
	}
	if r.store != nil {
		result = errors.Join(result, r.store.Close())
	}
	if r.broker != nil {
		r.broker.Close()
	}
	r.brokers.Close()
	if r.launch != nil {
		result = errors.Join(result, r.launch.Close())
	}
	if r.cluster != nil {
		r.cluster.Close()
	} else if r.client != nil {
		r.client.Close()
	}
	return result
}

func newWorkQueue(cfg Config, st state.State, store *journal.Journal, w *incusapi.Writer, members *memberDispatch) *workQueue {
	return &workQueue{st: st, native: w, members: members, managementIdentity: cfg.ManagementIdentity, filePools: slices.Clone(cfg.Observer.Pools),
		controller: cfg.ControllerID, store: store, apply: cfg.Apply,
		project: cfg.Incus.Project, metrics: cfg.Metrics}
}

// newApplier creates one of the queue's appliers. In cluster mode it has no
// writer until the queue binds it to the member of the node or record.
func (q *workQueue) newApplier(guard reconcile.Guard, options reconcile.Options) (*reconcile.Applier, error) {
	if q.members != nil {
		return reconcile.NewForMembers(q.store, guard, options)
	}
	return reconcile.New(q.native, q.store, guard, options)
}

func (q *workQueue) buildAppliers(cfg Config, options reconcile.Options) error {
	var err error
	if q.applier, err = q.newApplier(q.guard, options); err != nil {
		return err
	}
	if q.retainer, err = q.newApplier(q.retainGuard, reconcile.Options{}); err != nil {
		return err
	}
	if q.pruner, err = q.newApplier(q.pruneGuard, options); err != nil {
		return err
	}
	if cfg.PlanAdoption || len(cfg.AdoptionApprovals) > 0 {
		if q.adopter, err = q.newApplier(q.adoptGuard, reconcile.Options{Metrics: cfg.Metrics}); err != nil {
			return err
		}
		q.adoptionApprovals = slices.Clone(cfg.AdoptionApprovals)
	}
	if cfg.PlanJournalRecovery || len(cfg.JournalRecoveryApprovals) > 0 {
		if q.recoverer, err = q.newApplier(q.recoverGuard, reconcile.Options{Metrics: cfg.Metrics}); err != nil {
			return err
		}
		q.journalRecoveryApprovals = slices.Clone(cfg.JournalRecoveryApprovals)
	}
	return nil
}

// ServeIncusMetrics exposes project metrics and source readiness to the designated scraper.
func (r *Runtime) ServeIncusMetrics(ctx context.Context, log io.Writer) func() {
	return telemetry.StartIncusSocket(ctx, manifest.IncusMetricsSocket, r.client.ProjectMetrics, func(ctx context.Context) bool {
		active, err := readSource(ctx, r.st)
		return err == nil && active.Fresh && active.Revision.Commit != "" &&
			r.metrics.SourceRecentlyVerified(time.Now(), 2*r.source.interval)
	}, log)
}

// Run starts the COSI runtime. Output contains sanitized source and action
// status transitions. Cancel the context to stop before calling Close.
func (r *Runtime) Run(ctx context.Context, output io.Writer) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if r.status != nil {
		finished := make(chan struct{})
		go func() {
			defer close(finished)
			r.status.run(ctx)
		}()
		defer func() {
			cancel()
			<-finished
		}()
	}
	if r.metrics != nil {
		sampled := make(chan struct{})
		go func() {
			defer close(sampled)
			r.samplePending(ctx)
		}()
		defer func() {
			cancel()
			<-sampled
		}()
	}
	if output == nil {
		return r.engine.Run(ctx)
	}
	if r.events == nil {
		r.events = controlapi.NewHub(0)
	}
	locked := &lockedWriter{w: output}
	output = io.MultiWriter(locked, r.events)
	if r.status != nil {
		audit := func(event map[string]any) {
			r.events.PublishValue(event)
			_ = json.NewEncoder(locked).Encode(event)
		}
		served := make(chan struct{})
		go func() {
			defer close(served)
			r.serveControlAPI(ctx, audit)
		}()
		defer func() {
			cancel()
			<-served
		}()
	}
	updates := make(chan state.Event)
	for _, kind := range []resource.Metadata{
		metadata(sourceType, ""),
		metadata(statusType, ""),
		metadata(healthType, ""),
		metadata(brokerPolicyType, ""),
		metadata(dnsStatusType, ""),
		resource.NewMetadata(observer.Namespace, observer.CoverageType, "", resource.VersionUndefined),
	} {
		if err := r.st.WatchKind(ctx, kind, updates); err != nil {
			return err
		}
	}
	stopped := make(chan error, 1)
	go func() { stopped <- r.engine.Run(ctx) }()
	encoder := json.NewEncoder(output)
	for {
		select {
		case err := <-stopped:
			return err
		case event := <-updates:
			if err := encodeStatus(encoder, event); err != nil {
				cancel()
				return errors.Join(err, <-stopped)
			}
		}
	}
}

func (r *Runtime) samplePending(ctx context.Context) {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		query, cancel := context.WithTimeout(ctx, time.Second)
		entries, err := r.store.List(query)
		cancel()
		if err == nil {
			count := 0
			for _, entry := range entries {
				if entry.Pending != nil {
					count++
				}
			}
			r.metrics.Pending(count)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func encodeStatus(encoder *json.Encoder, event state.Event) error {
	if event.Type == state.Errored {
		return event.Error
	}
	if event.Type != state.Created && event.Type != state.Updated {
		return nil
	}
	switch value := event.Resource.(type) {
	case *sourceResource:
		current := value.TypedSpec()
		return encoder.Encode(struct {
			Kind      string
			Active    string
			Candidate string
			Fresh     bool
			Reason    string
			Detail    string `json:",omitempty"`
		}{"source", current.Revision.Commit, current.Candidate, current.Fresh, current.Reason, current.Detail})
	case *healthResource:
		current := value.TypedSpec()
		if old, ok := event.Old.(*healthResource); ok && old.TypedSpec().Mode == current.Mode && old.TypedSpec().Status == current.Status {
			return nil
		}
		return encoder.Encode(struct {
			Kind   string
			ID     string
			Mode   string
			Status string
		}{"health", value.Metadata().ID(), current.Mode, current.Status})
	case *statusResource:
		current := value.TypedSpec()
		return encoder.Encode(struct {
			Kind                    string
			ID                      string
			Revision                string
			Ready                   bool
			Retained                bool
			Reason                  string
			AdoptionApproval        journal.Digest           `json:",omitempty"`
			RebuildApproval         journal.Digest           `json:",omitempty"`
			RebuildFrom             string                   `json:",omitempty"`
			RebuildTo               string                   `json:",omitempty"`
			JournalRecoveryApproval journal.Digest           `json:",omitempty"`
			JournalRecoverable      int                      `json:",omitempty"`
			Recovery                reconcile.RecoveryStatus `json:",omitzero"`
		}{"action", value.Metadata().ID(), current.Revision.Commit, current.Ready, current.Retained, current.Reason,
			current.AdoptionApproval, current.RebuildApproval, current.RebuildFrom, current.RebuildTo,
			current.JournalRecoveryApproval, current.JournalRecoverable, current.Recovery})
	case *observer.Coverage:
		return encoder.Encode(struct {
			Kind     string
			Coverage observer.CoverageSpec
		}{"coverage", *value.TypedSpec()})
	case *dnsResource:
		status := value.TypedSpec()
		if old, ok := event.Old.(*dnsResource); ok && old.TypedSpec().Revision == status.Revision && old.TypedSpec().Reason == status.Reason {
			return nil
		}
		return encoder.Encode(struct {
			Kind     string
			Provider string
			Revision string
			Reason   string
		}{"dns", value.Metadata().ID(), status.Revision, status.Reason})
	case *policyResource:
		current := value.TypedSpec()
		return encoder.Encode(struct {
			Kind       string
			Generation uint64
			Reason     string
			// Material is the worst outstanding material delivery reason.
			Material string `json:",omitempty"`
		}{"broker_policy", current.Revision.Generation, current.Reason, current.MaterialReason})
	default:
		return nil
	}
}

// openBoundJournal binds the journal to the cluster ID read over the
// verified connection. Normal reconciliation never creates the ID. The
// one-time migration of a journal still bound to the pinned server key
// creates a missing ID, but only after that journal validates under the key
// binding.
func openBoundJournal(ctx context.Context, client *incusapi.Client, cfg Config, key journal.Binding) (*journal.Journal, error) {
	cluster, err := client.ClusterID(ctx)
	if errors.Is(err, incusapi.ErrClusterIDMissing) && !cfg.InitializeJournal {
		if verifyErr := journal.VerifyBinding(ctx, cfg.JournalPath, key); verifyErr != nil {
			return nil, errors.Join(err, verifyErr)
		}
		if cluster, err = client.EnsureClusterID(ctx, uuid.New()); err != nil {
			return nil, err
		}
		// Incus checks the ETag outside its update transaction. Read the
		// ID again so a concurrent writer's value cannot split the journals.
		again, err := client.ClusterID(ctx)
		if err != nil || again != cluster {
			return nil, errors.New("the Incus cluster ID changed while it was created; restart to migrate the journal")
		}
	}
	if err != nil {
		return nil, err
	}
	return openClusterBoundJournal(ctx, cfg, key, cluster)
}

// openClusterBoundJournal migrates a journal still bound to the pinned server
// key to the cluster ID, in standalone and in cluster mode. The migration
// first validates the whole journal under the key binding, so a journal of
// another server or cluster fails closed.
func openClusterBoundJournal(ctx context.Context, cfg Config, key journal.Binding, cluster uuid.UUID) (*journal.Journal, error) {
	binding := key
	binding.Server = cluster
	if !cfg.InitializeJournal {
		if err := journal.MigrateServerBinding(ctx, cfg.JournalPath, key, binding); err != nil {
			return nil, err
		}
	}
	return openJournal(ctx, cfg, binding)
}
