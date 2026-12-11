package engine

import (
	"context"
	"encoding/json"
	"errors"
	"io"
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
	PoolApprovals      []string
	Incus              incusapi.Config
	Git                gitsource.Config
	Observer           observer.Options
	BrokerPolicy       BrokerPolicyConfig
	CredentialsDir     string
	Certificates       CertificateConfig
	Launch             reconcile.LaunchConfig
	JournalPath        string
	ControllerID       uuid.UUID
	PollInterval       time.Duration
	InitializeJournal  bool
	Apply              bool
	AllowPower         bool
	DiskWorker         incusapi.DiskWorkerConfig
	PrivateRegistry    PrivateRegistryConfig
	RebuildApprovals         []journal.Digest
	PlanAdoption             bool
	AdoptionApprovals        []journal.Digest
	PlanJournalRecovery      bool
	JournalRecoveryApprovals []journal.Digest
	Metrics                  *telemetry.Reconcile
}

type Runtime struct {
	st         state.State
	engine     *cosi.Runtime
	client     *incusapi.Client
	git        *gitsource.Source
	source     *sourceController
	management *managementLifecycle
	store      *journal.Journal
	broker     *brokercontrol.Client
	launch     *reconcile.LaunchVolumes
	metrics    *telemetry.Reconcile
	status     *statusPublisher
	// authority resolves every provider credential inside the reconciler.
	authority *material.Authority
	trigger    *sourceTrigger
	events     *controlapi.Hub
	// controlStateDir is the reconciler-private persistent directory that
	// holds the control API server key.
	controlStateDir string
}

func New(ctx context.Context, cfg Config) (*Runtime, error) {
	if cfg.Git.ClusterMembers != nil {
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
	result := &Runtime{metrics: cfg.Metrics}
	if err := result.setup(ctx, cfg, binding); err != nil {
		_ = result.Close()
		return nil, err
	}
	return result, nil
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

func (r *Runtime) setup(ctx context.Context, cfg Config, binding journal.Binding) error {
	var err error
	r.client, err = incusapi.Connect(ctx, cfg.Incus)
	if err != nil {
		return errors.New("could not connect to the pinned Incus server")
	}
	w, err := incusapi.NewWriter(r.client)
	if err != nil {
		return err
	}
	if err := w.CheckMemberInventory(ctx, cfg.Observer.Pools); err != nil {
		return err
	}
	cfg.Observer.Metrics = cfg.Metrics
	o, err := observer.New(r.client, cfg.Observer)
	if err != nil {
		return err
	}
	r.store, err = openJournal(ctx, w, cfg, binding)
	if err != nil {
		return err
	}
	r.git, err = gitsource.New(ctx, cfg.Git)
	if err != nil {
		return err
	}

	r.st = state.WrapCore(inmem.NewState())
	r.engine, err = cosi.NewRuntime(r.st, zap.NewNop())
	if err != nil {
		return err
	}
	q := &workQueue{st: r.st, native: w, managementIdentity: cfg.ManagementIdentity, filePools: slices.Clone(cfg.Observer.Pools), controller: cfg.ControllerID, poolApprovals: slices.Clone(cfg.PoolApprovals), store: r.store, apply: cfg.Apply, project: cfg.Incus.Project, metrics: cfg.Metrics}
	options := reconcile.Options{AllowPower: cfg.AllowPower, RebuildApprovals: cfg.RebuildApprovals, Metrics: cfg.Metrics}
	// The reconciler is the material authority: it holds every provider
	// credential and resolves workload material, DNS tokens and registry
	// credentials itself. The broker holds none.
	var (
		certMgr   *certs.Manager
		authority *material.Authority
		delivery  *materialDelivery
	)
	if cfg.Certificates.Enabled() && cfg.Apply {
		certMgr, err = certs.NewManager(certs.Config{
			StorageDir: cfg.Certificates.StorageDir,
			ACMECA:     cfg.Certificates.ACMECA,
			ACMEEmail:  cfg.Certificates.ACMEEmail,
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
		r.authority = authority
	}
	if cfg.PrivateRegistry.enabled() {
		options.PrivateOCI = privateOCIOptions(cfg.PrivateRegistry, r.store, w, cfg.ControllerID, cfg.BrokerPolicy.Epoch, authority)
	}
	if cfg.DiskWorker.Enabled() {
		options.PrepareDisk = func(ctx context.Context, image manifest.ImageSpec, authorize func(context.Context) error) (string, func(), error) {
			return w.PrepareDiskWorker(ctx, cfg.DiskWorker, cfg.ControllerID, image, authorize)
		}
		options.RemoveDiskWorker = func(ctx context.Context, image manifest.ImageSpec) {
			w.RemovePreparedDiskWorker(ctx, cfg.DiskWorker, cfg.ControllerID, image)
		}
	}
	q.applier, err = reconcile.New(w, r.store, q.guard, options)
	if err != nil {
		return err
	}
	q.retainer, err = reconcile.New(w, r.store, q.retainGuard, reconcile.Options{})
	if err != nil {
		return err
	}
	q.pruner, err = reconcile.New(w, r.store, q.pruneGuard, options)
	if err != nil {
		return err
	}
	if cfg.PlanAdoption || len(cfg.AdoptionApprovals) > 0 {
		q.adopter, err = reconcile.New(w, r.store, q.adoptGuard, reconcile.Options{Metrics: cfg.Metrics})
		if err != nil {
			return err
		}
		q.adoptionApprovals = slices.Clone(cfg.AdoptionApprovals)
	}
	if cfg.PlanJournalRecovery || len(cfg.JournalRecoveryApprovals) > 0 {
		q.recoverer, err = reconcile.New(w, r.store, q.recoverGuard, reconcile.Options{Metrics: cfg.Metrics})
		if err != nil {
			return err
		}
		q.journalRecoveryApprovals = slices.Clone(cfg.JournalRecoveryApprovals)
	}
	s := &sourceController{git: r.git, store: r.store, project: cfg.Incus.Project, pools: cfg.Observer.Pools, interval: cfg.PollInterval,
		metrics: cfg.Metrics, launch: cfg.Launch, managementIdentity: cfg.ManagementIdentity}
	if cfg.ManagementDir != "" {
		coordinator := &management.Coordinator{Writer: w, Dir: cfg.ManagementDir, Owner: cfg.ControllerID,
			Bootstrap: cfg.BootstrapRevision, Identity: cfg.ManagementIdentity}
		r.management = &managementLifecycle{
			coordinator: coordinator,
			store:       r.store,
			dir:         cfg.ManagementDir,
			identity:    cfg.ManagementIdentity,
			manualOnly:  cfg.BrokerPolicy.TCPClient != nil,
		}
		s.handoff = r.management
	}
	r.trigger, r.events, r.controlStateDir = newSourceTrigger(), controlapi.NewHub(0), filepath.Dir(cfg.JournalPath)
	s.trigger = r.trigger
	r.source = s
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
		if r.broker == nil {
			r.broker, err = brokercontrol.NewClient(filepath.Join(cfg.BrokerPolicy.ControlDir, brokercontrol.SocketName))
		}
		if err != nil {
			return err
		}
		q.stager, err = reconcile.New(w, r.store, q.stageGuard, options)
		if err != nil {
			return err
		}
		if cfg.Launch.Enabled() {
			r.launch, err = reconcile.OpenLaunchVolumes(cfg.Launch)
			if err != nil {
				return err
			}
			q.launch = &boundLauncher{native: w, volumes: r.launch, rpc: r.broker,
				epoch: cfg.BrokerPolicy.Epoch, options: options, material: delivery}
		}
		controller := &policyController{store: r.store, native: w, rpc: r.broker, st: r.st, epoch: cfg.BrokerPolicy.Epoch, material: delivery}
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
			store:      r.store,
			st:         r.st,
			rpc:        r.broker,
			epoch:      cfg.BrokerPolicy.Epoch,
			manager:    certMgr,
			authority:  authority,
			metrics:    cfg.Metrics,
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
			project: cfg.Incus.Project, epoch: cfg.BrokerPolicy.Epoch}
	}
	return r.engine.RegisterQController(q)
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
	if r.launch != nil {
		result = errors.Join(result, r.launch.Close())
	}
	if r.client != nil {
		r.client.Close()
	}
	return result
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
		}{"source", current.Revision.Commit, current.Candidate, current.Fresh, current.Reason})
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
			Kind             string
			ID               string
			Revision         string
			Ready            bool
			Retained         bool
			Reason           string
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

// openJournal binds the journal to the cluster ID read over the verified
// connection. Normal reconciliation never creates the ID. The one-time
// migration of a journal still bound to the pinned server key creates a
// missing ID, but only after that journal validates under the key binding.
func openJournal(ctx context.Context, w *incusapi.Writer, cfg Config, key journal.Binding) (*journal.Journal, error) {
	cluster, err := w.ClusterID(ctx)
	if errors.Is(err, incusapi.ErrClusterIDMissing) && !cfg.InitializeJournal {
		legacy, openErr := journal.Open(ctx, cfg.JournalPath, key)
		if openErr != nil {
			return nil, errors.Join(err, openErr)
		}
		if err := legacy.Close(); err != nil {
			return nil, err
		}
		if cluster, err = w.EnsureClusterID(ctx, uuid.New()); err != nil {
			return nil, err
		}
		// Incus checks the ETag outside its update transaction. Read the
		// ID again so a concurrent writer's value cannot split the journals.
		again, err := w.ClusterID(ctx)
		if err != nil || again != cluster {
			return nil, errors.New("the Incus cluster ID changed while it was created; restart to migrate the journal")
		}
	}
	if err != nil {
		return nil, err
	}
	return openClusterJournal(ctx, cfg.JournalPath, cfg.InitializeJournal, key, cluster)
}

// openClusterJournal migrates a journal still bound to the pinned server key
// to the cluster ID. The migration first validates the whole journal under
// the key binding, so a journal of another server or cluster fails closed.
func openClusterJournal(ctx context.Context, path string, initialize bool, key journal.Binding, cluster uuid.UUID) (*journal.Journal, error) {
	binding := key
	binding.Server = cluster
	if initialize {
		return journal.Initialize(ctx, path, binding)
	}
	store, err := journal.Open(ctx, path, binding)
	if !errors.Is(err, journal.ErrWrongJournal) {
		return store, err
	}
	if err := journal.MigrateServerBinding(ctx, path, key, binding); err != nil {
		return nil, err
	}
	return journal.Open(ctx, path, binding)
}
