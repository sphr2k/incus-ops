package bootstrap

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/gitsource"
	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
)

type Options struct {
	Git                                         gitsource.Config
	Revision, StateDir, Network                 string
	ClusterMember                               string // scope to this member; Endpoint is any member of its cluster
	ReviewedPlan                                string
	Preview                                     func(LivePlan) error
	OnReviewed                                  func(LivePlan)
	Progress                                    func(string)
	Endpoint, ServerCert, ClientCert, ClientKey string
	ACMECA, ACMEEmail                           string
	BrokerTokens                                map[string]string
	PoolApprovals                               []string
	Checkpoints                                 CheckpointStore
	BrokerControl                               *TCPControlOptions
}

// TCPControlOptions wires the private ConnectRPC TCP/mTLS management endpoint
// into bootstrapped management roles and readiness probes.
type TCPControlOptions struct {
	Member             uuid.UUID
	ListenAddress      string
	ConnectURL         string
	BrokerCertPath     string
	BrokerKeyPath      string
	ReconcilerCertPath string
	ReconcilerKeyPath  string
	CAPath             string
	BrokerPins         []string
	ReconcilerPins     []string
}

func (o *TCPControlOptions) validate(deployment uuid.UUID) error {
	if o == nil {
		return nil
	}
	host, port, err := net.SplitHostPort(o.ListenAddress)
	if err != nil || net.ParseIP(host) == nil || net.ParseIP(host).IsUnspecified() || port == "" {
		return errors.New("bootstrap TCP control requires an explicit bind IP and port")
	}
	if len(o.ReconcilerPins) == 0 {
		return errors.New("bootstrap TCP control requires reconciler peer pins")
	}
	for _, file := range []string{o.BrokerCertPath, o.BrokerKeyPath, o.ReconcilerCertPath, o.ReconcilerKeyPath, o.CAPath} {
		if !path.IsAbs(file) || path.Clean(file) != file || strings.HasPrefix(file, "/ops-socket/") || file == "/ops-socket" {
			return errors.New("bootstrap TCP control TLS paths must be absolute and outside workload sockets")
		}
	}
	if !o.probe(deployment).Valid() {
		return errors.New("bootstrap TCP control options are invalid")
	}
	return nil
}

func (o *TCPControlOptions) probe(deployment uuid.UUID) incusapi.BrokerControlTCPProbe {
	if o == nil {
		return incusapi.BrokerControlTCPProbe{}
	}
	return incusapi.BrokerControlTCPProbe{
		URL:        o.ConnectURL,
		Deployment: deployment,
		Member:     o.Member,
		CertPath:   o.ReconcilerCertPath,
		KeyPath:    o.ReconcilerKeyPath,
		CAPath:     o.CAPath,
		BrokerPins: slices.Clone(o.BrokerPins),
	}
}

type checkpoint struct {
	Owner, Epoch uuid.UUID
	Binding      string
	// Scope is the opaque version 1 scope. Target replaces it.
	Scope      string      `json:",omitempty"`
	Target     targetScope `json:",omitzero"`
	Revision   string      `json:",omitempty"`
	Broker     string      `json:",omitempty"`
	Reconciler string      `json:",omitempty"`
	Authorized bool
	PlanOnly   bool `json:",omitempty"`
}

type deployment struct {
	writer        *incusapi.Writer
	layout        layout
	state         checkpoint
	identity      string
	uid, gid      uint32
	volumes       map[string]incusapi.BootstrapVolume
	brokerControl *TCPControlOptions
}

var networkName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,62}$`)

func (cfg Options) Validate() error {
	if !gitRevision.MatchString(cfg.Revision) || (cfg.Checkpoints == nil && !filepath.IsAbs(cfg.StateDir)) || (cfg.Network != "" && !networkName.MatchString(cfg.Network)) ||
		cfg.Endpoint == "" || !filepath.IsAbs(cfg.ServerCert) || !filepath.IsAbs(cfg.ClientCert) || !filepath.IsAbs(cfg.ClientKey) {
		return errors.New("apply requires an exact revision, absolute state and TLS paths and an Incus endpoint")
	}
	return nil
}

// Apply stages the authorized Git snapshot and gives the running reconciler
// the only writer authorization. The retained workstation checkpoint binds
// retries to the same identities and target.
func Apply(ctx context.Context, cfg Options, source *gitsource.Source, result gitsource.Result, set manifest.Set, plan manifest.BootstrapPlan) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	if !result.Fresh || result.Snapshot.Revision != cfg.Revision {
		return errors.New("the Git snapshot does not match the authorized bootstrap revision")
	}
	if plan.Reconciler.Spec.NetworkRef != nil && plan.Broker.Spec.NetworkRef != nil {
		cfg.Network = ""
	}
	project := set.Project.Metadata.Name
	identity, err := set.ManagementIdentity()
	if err != nil {
		return err
	}
	l, err := makeLayout(set, plan, cfg)
	defer func() {
		for _, files := range l.files {
			for _, file := range files {
				clear(file.data)
			}
		}
	}()
	if err != nil {
		return err
	}
	pin, err := readInput(cfg.ServerCert, false)
	if err != nil {
		return fmt.Errorf("read the Incus server pin: %w", err)
	}
	spec := set.IncusOps.Spec.Credentials
	cert, _ := findCredential(set, spec.IncusClientCertificate)
	key, _ := findCredential(set, spec.IncusClientKey)
	tls := incusapi.Config{Endpoint: cfg.Endpoint, Project: project, ServerCertPEM: string(pin), ClusterMember: cfg.ClusterMember}
	for _, file := range l.files[0] {
		switch file.credential {
		case cert:
			tls.ClientCertPEM = string(file.data)
		case key:
			tls.ClientKeyPEM = string(file.data)
		}
	}
	client, err := incusapi.Connect(ctx, tls)
	if errors.Is(err, incusapi.ErrClusterMember) {
		return errors.New("the cluster member is invalid, the server is not clustered or the member does not answer through the endpoint")
	}
	if err != nil {
		return fmt.Errorf("bootstrap could not authenticate to the pinned Incus endpoint: %w", err)
	}
	defer client.Close()
	writer, err := incusapi.NewWriter(client)
	if err != nil {
		return err
	}
	scope, err := newScopeInputs(cfg, project, pin)
	if err != nil {
		return err
	}
	store := cfg.Checkpoints
	want := checkpointExpectation{state: checkpoint{PlanOnly: cfg.Preview != nil}}
	if store != nil {
		want.scope = &scope
		want.state.Target = scope.target
		want.state.Revision = cfg.Revision
		want.state.Broker = plan.Broker.Metadata.Name
		want.state.Reconciler = plan.Reconciler.Metadata.Name
	} else {
		root, err := openCheckpoint(cfg.StateDir)
		if err != nil {
			return err
		}
		defer func() { _ = root.Close() }()
		lock, err := policy.LockWriter(root)
		if err != nil {
			return errors.New("bootstrap checkpoint is already in use or cannot be locked")
		}
		defer func() { _ = lock.Close() }()
		store = fileCheckpointStore{root}
	}
	bindingDigest := func(endpoint, server string) string {
		parts := []string{endpoint, server, project, cfg.Network,
			cfg.Git.URL, cfg.Git.Ref, cfg.Git.Path, cfg.Revision, identity, "broker-control-rpc-v1"}
		if cfg.ClusterMember != "" {
			parts = append(parts, "cluster-member", cfg.ClusterMember)
		}
		binding := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
		return hex.EncodeToString(binding[:])
	}
	want.state.Binding = bindingDigest(scope.target.Endpoint, scope.target.ServerKey)
	want.legacyBinding = bindingDigest(cfg.Endpoint, string(pin))
	d := deployment{writer: writer, layout: l, identity: identity, volumes: make(map[string]incusapi.BootstrapVolume), brokerControl: cfg.BrokerControl}
	if cfg.Preview != nil {
		d.state, err = reservePlan(ctx, store, want)
	} else {
		d.state, err = loadStoredCheckpoint(ctx, store, want)
	}
	if err != nil {
		return err
	}
	if err := cfg.BrokerControl.validate(d.state.Owner); err != nil {
		return err
	}
	if cfg.ReviewedPlan != "" {
		current, err := source.Poll(ctx)
		if err != nil || !current.Fresh || current.Snapshot.Revision != cfg.Revision {
			return errors.New("the Git revision changed after the bootstrap plan was reviewed")
		}
	}
	// Observe and plan read-only. Preview ends here; the explicitly
	// authorized executor below starts only after the reviewed plan is
	// still the live plan.
	if cfg.Preview != nil {
		return cfg.Preview(d.livePlan(ctx, writer, cfg, set, plan, pin))
	}
	if cfg.ReviewedPlan != "" {
		review := d.livePlan(ctx, writer, cfg, set, plan, pin)
		if err := approve(review, cfg.ReviewedPlan); err != nil {
			return err
		}
		if cfg.OnReviewed != nil {
			cfg.OnReviewed(review)
		}
		if cfg.Progress != nil {
			cfg.Progress("Plan verified")
		}
	}
	if d.state.PlanOnly {
		d.state.PlanOnly = false
		if err := saveStoredCheckpoint(ctx, store, d.state); err != nil {
			return err
		}
	}
	if err := d.platform(ctx, set, plan, cfg); err != nil {
		return err
	}
	if cfg.Progress != nil {
		cfg.Progress("Platform ready; staging management roles")
	}
	if err := d.stage(ctx, cfg, set, pin); err != nil {
		return err
	}

	if cfg.Progress != nil {
		cfg.Progress("Management roles staged; waiting for handoff")
	}
	readyCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	reconcilerMarker := cfg.Revision + "\n" + identity + "\n"
	if err := d.waitFor(readyCtx, "management roles did not become ready", func() (bool, error) {
		return d.rolesReady(readyCtx, reconcilerMarker)
	}); err != nil {
		return err
	}
	if !d.state.Authorized {
		verified, err := source.Poll(readyCtx)
		if err != nil || !verified.Fresh || verified.Snapshot.Revision != cfg.Revision {
			return errors.New("the Git ref changed during bootstrap and the staged reconciler remains paused")
		}
		d.state.Authorized = true
		if err := saveStoredCheckpoint(ctx, store, d.state); err != nil {
			return err
		}
	}
	if err := d.volumes[handoff].Publish(readyCtx, "/"+HandoffFile, d.uid, d.gid, 0600, []byte(reconcilerMarker)); err != nil {
		return fmt.Errorf("publish management handoff: %w", err)
	}
	return d.waitFor(readyCtx, "handoff is recorded but the running broker has not acknowledged the reconciler policy", func() (bool, error) {
		return d.policyAcknowledged(readyCtx)
	})
}

func openCheckpoint(dir string) (*os.Root, error) {
	if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, errors.New("cannot create the private bootstrap checkpoint directory")
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		return nil, errors.New("bootstrap checkpoint directory must have mode 0700")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, errors.New("cannot open the bootstrap checkpoint directory")
	}
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		_ = root.Close()
		return nil, errors.New("bootstrap checkpoint directory changed while opening")
	}
	return root, nil
}

func (d deployment) platform(ctx context.Context, set manifest.Set, plan manifest.BootstrapPlan, cfg Options) error {
	// Resume after authorization without a second Project or pool writer.
	if !d.state.Authorized {
		project := set.Project.Spec.Incus
		if err := d.writer.EnsureManagedProject(ctx, set.Project.Metadata.Name, d.state.Owner,
			api.ProjectPut{Description: project.Description, Config: project.Config}, ctx.Err); err != nil {
			return fmt.Errorf("prepare Project: %w", err)
		}
		for _, pool := range set.StoragePools {
			if !slices.Contains(plan.Pools, pool.Metadata.Name) {
				continue
			}
			approval, err := d.writer.EnsureManagedPool(ctx, pool.Metadata.Name, pool.Spec.Incus.Driver, d.state.Owner, pool.Spec.Existing, cfg.PoolApprovals, ctx.Err)
			if errors.Is(err, incusapi.ErrPoolApproval) {
				return fmt.Errorf("pool %s already exists. Review its backing and retry with -approve-pool-adoption %s", pool.Metadata.Name, approval)
			}
			if err != nil {
				return fmt.Errorf("prepare pool %s: %w", pool.Metadata.Name, err)
			}
		}
	}
	for _, network := range plan.Networks {
		if d.state.Authorized {
			if !d.writer.NetworkReady(ctx, network, d.state.Owner) {
				return fmt.Errorf("verify network %s: %w", network.Metadata.Name, incusapi.ErrManagedNetwork)
			}
		} else if err := d.writer.EnsureNetwork(ctx, network, d.state.Owner, ctx.Err); err != nil {
			return fmt.Errorf("prepare network %s: %w", network.Metadata.Name, err)
		}
	}
	index := set.NetworkIndex()
	for _, role := range []manifest.Instance{plan.Reconciler, plan.Broker} {
		if ref := role.Spec.NetworkRef; ref != nil && !d.writer.NetworkUsable(ctx, index[ref.Name], d.state.Owner) {
			return fmt.Errorf("network %s is unavailable in the declared project", ref.Name)
		}
	}
	if cfg.Network == "" {
		return nil
	}
	network, _, err := d.writer.GetNetwork(ctx, cfg.Network)
	if err != nil || network == nil || network.Name != cfg.Network || !network.Managed {
		return errors.New("the assigned Incus network is unavailable in the declared project")
	}
	return nil
}

func (d deployment) waitFor(ctx context.Context, reason string, check func() (bool, error)) error {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		if ready, err := check(); ready || err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s: %w", reason, ctx.Err())
		case <-ticker.C:
		}
	}
}

func (d deployment) rolesReady(ctx context.Context, marker string) (bool, error) {
	for _, role := range d.layout.roles {
		live, err := d.readRole(ctx, role)
		if err != nil {
			return false, err
		}
		if live.StatusCode == api.Stopped || live.StatusCode == api.Error {
			return false, fmt.Errorf("management Instance %s exited before readiness", role.Name)
		}
		if live.StatusCode != api.Running {
			return false, nil
		}
	}
	for _, ready := range []struct{ volume, name, value string }{
		{handoff, "/" + ReadyFile, marker},
		{brokerState, "/private/" + ReadyFile, d.identity + "\n"},
	} {
		data, err := d.volumes[ready.volume].Read(ctx, ready.name, d.uid, d.gid, 0600, 128)
		if api.StatusErrorCheck(err, http.StatusNotFound) {
			return false, nil
		}
		if err != nil || string(data) != ready.value {
			return false, errors.New("management readiness marker did not match the bootstrap")
		}
	}
	return true, nil
}

func (d deployment) policyAcknowledged(ctx context.Context) (bool, error) {
	role, err := d.readRole(ctx, d.layout.roles[0])
	if err != nil || role.StatusCode != api.Running {
		return false, err
	}
	if d.brokerControl != nil {
		return d.writer.ProbeBrokerControlTCP(ctx, role.Name, d.uid, d.gid, d.state.Epoch, d.brokerControl.probe(d.state.Owner))
	}
	return d.writer.ProbeBrokerControl(ctx, role.Name, d.uid, d.gid, d.state.Epoch)
}
