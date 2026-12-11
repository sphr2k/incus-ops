package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"sync"

	"github.com/google/uuid"
	"github.com/kballard/go-shellquote"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/brokercontrol"
	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/reconcile"
)

// A member broker is the broker the reconciler runs on an enrolled member
// other than the original one (CLUSTER-DEPLOYMENT.md §4). The reconciler
// creates and owns it through that member's writer, authenticates it with
// identities from the internal issuer (ADR-041), and reaches it over its
// private TCP control endpoint. Its name carries the management prefix, so
// no manifest can declare, adopt or prune it.
const (
	memberBrokerPrefix = "ops-broker-"
	// memberBrokerInitKey records, before the broker's first start, the
	// digest of the init executable read from the never-started broker. A
	// restarted reconciler finds the same bytes on the member's wrapper
	// volume under that digest. Only the Incus API writes instance config.
	memberBrokerInitKey = "user.incus-ops.init-digest"

	memberBrokerControlVolume = "ops-broker-control"
	memberBrokerStateVolume   = "ops-broker-state"
	memberBrokerTLSVolume     = "ops-broker-tls"

	memberBrokerControlTarget = "/ops-broker-control"
	memberBrokerStateTarget   = "/ops-state"
	memberBrokerSocketTarget  = "/ops-socket"
	memberBrokerTLSTarget     = "/ops-broker-tls"
)

var (
	// errMemberBroker holds a secret-bound workload while its member's
	// broker is not created, started, acknowledged or holding material yet.
	errMemberBroker = errors.New("member broker is not ready")

	memberBrokerName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,50}[a-z0-9])?$`)
)

// memberBrokerConfig is what every member broker shares.
type memberBrokerConfig struct {
	// deployment is the controller ID: the owner marker and the control
	// identity's deployment.
	deployment uuid.UUID
	// identity is the management identity that marks created volumes and
	// the broker instance, as bootstrap marks its roles.
	identity string
	// launch names the launch volumes; Init is filled per member.
	launch reconcile.LaunchConfig
	// localMember is the reconciler's own member, the original one.
	localMember string
	options     reconcile.Options
}

// memberRelease is the pinned management release and the deployment's
// network, as the accepted snapshot declares them for the broker role.
type memberRelease struct {
	source api.InstanceSource
	// network is the managed network of the broker role.
	network string
}

// memberBroker is one member's broker as the reconciler drives it.
type memberBroker struct {
	member manifest.MemberEnrollment
	epoch  uuid.UUID
	origin string
	rpc    *brokercontrol.Client
	// material delivers workload material to this broker only.
	material *materialDelivery

	mu sync.Mutex
	// launch is set once the broker runs and the member's launch volumes
	// are prepared; nil holds bound starts on this member.
	launch *boundLauncher
	// writer is the member writer launch was prepared with.
	writer *incusapi.Writer
	// release caches the fingerprint of the pinned release imported on the
	// member, by registry alias.
	release map[string]string
	// pin is the broker leaf pin the member client currently accepts.
	pin brokercontrol.PeerPin
	// prepared avoids rereading the init executable and restaging files
	// every round: it holds the launch volumes prepared for one broker
	// incarnation through one writer, and the TLS generation staged.
	prepared preparedMember
}

type preparedMember struct {
	writer   *incusapi.Writer
	instance string
	init     journal.Digest
	volumes  *reconcile.LaunchVolumes
	tls      string
}

func (b *memberBroker) instanceName() string { return memberBrokerPrefix + b.member.Name }

// launcher is the broker's launcher, or nil while it is not ready.
func (b *memberBroker) launcher() *boundLauncher {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.launch
}

func (b *memberBroker) setLauncher(w *incusapi.Writer, launch *boundLauncher) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.writer, b.launch = w, launch
}

// memberBrokers are the brokers of every enrolled member except the
// original one, which keeps its bootstrap broker and broker client.
type memberBrokers struct {
	cfg     memberBrokerConfig
	issuer  brokercontrol.ControlIssuer
	clients *brokercontrol.MemberClients
	members *memberDispatch
	store   *journal.Journal
	byID    map[string]*memberBroker

	mu sync.Mutex
	// reconciler is the reconciler leaf the member clients present.
	reconciler []byte
}

// newMemberBrokers issues the control identities of every member broker,
// binds one client per enrollment, and prepares material delivery for each.
// Only enrollments of the cluster configuration are issued an identity: the
// issuer signs what it is asked for and does not authorize.
func newMemberBrokers(ctx context.Context, cfg memberBrokerConfig, iss brokercontrol.ControlIssuer, cluster *ClusterConfig,
	members *memberDispatch, store *journal.Journal, retention *bindingRetention,
) (*memberBrokers, error) {
	set := &memberBrokers{cfg: cfg, issuer: iss, members: members, store: store, byID: make(map[string]*memberBroker)}
	var peers []brokercontrol.MemberPeer
	var reconciler brokercontrol.MemberCredentials
	for _, member := range cluster.Members {
		if member.Name == cluster.StandaloneMember {
			continue
		}
		// The issuer does not authorize: issue only for an enrollment of
		// this deployment that the journal opened with.
		if enrolled, ok := store.EnrolledMember(member.Enrollment); !ok || enrolled.Name != member.Name ||
			member.Broker.Enrollment != member.Enrollment || member.Broker.Deployment != cfg.deployment {
			return nil, fmt.Errorf("cluster member %s is not enrolled for a broker of this deployment", member.Name)
		}
		creds, err := brokercontrol.IssueMemberCredentials(ctx, iss, cfg.deployment, member.Enrollment, member.Broker.Epoch, member.Broker.Origin)
		if err != nil {
			return nil, fmt.Errorf("issue broker control identity of cluster member %s: %w", member.Name, err)
		}
		reconciler = creds
		peers = append(peers, creds.Peer)
		set.byID[member.Enrollment.String()] = &memberBroker{
			member:   manifest.MemberEnrollment{Name: member.Name, ID: member.Enrollment},
			epoch:    member.Broker.Epoch,
			origin:   member.Broker.Origin,
			material: retention.delivery(member.Enrollment.String()),
			release:  make(map[string]string),
			pin:      creds.Peer.Pins[0],
		}
	}
	if len(peers) == 0 {
		return nil, nil
	}
	clients, err := brokercontrol.NewMemberClients(cfg.deployment, reconciler.Reconciler, reconciler.Roots, peers)
	if err != nil {
		return nil, err
	}
	set.clients, set.reconciler = clients, slices.Clone(reconciler.Reconciler.Certificate[0])
	for id, broker := range set.byID {
		broker.rpc, err = clients.ForMember(uuid.MustParse(id))
		if err != nil {
			clients.Close()
			return nil, err
		}
	}
	return set, nil
}

func (s *memberBrokers) Close() {
	if s != nil && s.clients != nil {
		s.clients.Close()
	}
}

// broker returns the broker of the member with enrollment ID id.
func (s *memberBrokers) broker(id string) *memberBroker {
	if s == nil {
		return nil
	}
	return s.byID[id]
}

// release reads the pinned release and the deployment network from the
// accepted snapshot's broker role.
func releaseOf(g *graph) (memberRelease, error) {
	if g == nil || g.incusOps == nil {
		return memberRelease{}, errors.New("the accepted snapshot declares no management roles")
	}
	key := manifest.Identity{Kind: manifest.InstanceKind, Project: g.incusOps.Metadata.Project, Name: g.incusOps.Spec.BrokerRef.Name}
	n, ok := g.nodes[nativeID(key)]
	if !ok || n.instance == nil {
		return memberRelease{}, errors.New("the accepted snapshot has no broker role")
	}
	image, ok := n.instance.Spec.ImportImage()
	if !ok || image.Source.OCI == nil {
		return memberRelease{}, errors.New("the broker role has no public OCI release image")
	}
	source := image.Source.OCI.NativePublicSource()
	if source == nil {
		return memberRelease{}, errors.New("the broker role's release image is not public")
	}
	release := memberRelease{source: api.InstanceSource{Type: source.Type, Server: source.Server, Protocol: source.Protocol, Alias: source.Alias}}
	if n.instance.Spec.NetworkRef != nil {
		release.network = n.instance.Spec.NetworkRef.Name
	}
	return release, nil
}

// originAddress returns the listen address of a broker origin and its IP. A
// member broker binds its control listener to the static address of its NIC,
// so the origin must name an IP literal.
func originAddress(origin string) (string, net.IP, error) {
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "https" {
		return "", nil, errors.New("member broker origin is not an HTTPS origin")
	}
	ip := net.ParseIP(u.Hostname())
	if ip == nil || ip.IsUnspecified() {
		return "", nil, errors.New("member broker origin must name an IP address")
	}
	port := u.Port()
	if port == "" {
		port = "443"
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return "", nil, errors.New("member broker origin has an invalid port")
	}
	return net.JoinHostPort(ip.String(), port), ip, nil
}

// tlsFiles is one issued generation of the broker's control credentials on
// its TLS volume. Files are immutable: a renewal adds a directory, and the
// broker restarts on it.
type tlsFiles struct {
	directory string
	chain     []byte
	key       []byte
	bundle    []byte
	pins      []brokercontrol.PeerPin
}

func newTLSFiles(creds brokercontrol.MemberCredentials) tlsFiles {
	sum := sha256.New()
	for _, part := range [][]byte{creds.BrokerChainPEM, creds.BrokerKeyPEM, creds.TrustBundlePEM} {
		sum.Write([]byte(strconv.Itoa(len(part))))
		sum.Write(part)
	}
	for _, pin := range creds.ReconcilerPins {
		sum.Write(pin[:])
	}
	return tlsFiles{directory: "/tls-" + hex.EncodeToString(sum.Sum(nil))[:32], chain: creds.BrokerChainPEM, key: creds.BrokerKeyPEM,
		bundle: creds.TrustBundlePEM, pins: slices.Clone(creds.ReconcilerPins)}
}

// args is the broker's command line, as bootstrap starts the original broker
// but with its own epoch, enrollment and TCP control.
func (b *memberBroker) args(deployment uuid.UUID, listen string, files tlsFiles) []string {
	tls := memberBrokerTLSTarget + files.directory
	args := []string{incusapi.BootstrapBinary, "broker", "run",
		"-control-dir", memberBrokerControlTarget,
		"-state-dir", memberBrokerStateTarget + "/private",
		"-socket-dir", memberBrokerSocketTarget,
		"-epoch", b.epoch.String(), "-initialize-state",
		"-control-listen", listen,
		"-control-deployment", deployment.String(),
		"-control-member", b.member.ID.String(),
		"-control-tls-cert", tls + "/chain.pem",
		"-control-tls-key", tls + "/key.pem",
		"-control-client-ca", tls + "/ca.pem",
	}
	for _, pin := range files.pins {
		args = append(args, "-control-reconciler-pin", hex.EncodeToString(pin[:]))
	}
	return args
}

// memberBrokerState is what provisioning observed, for status.
type memberBrokerState struct {
	release      string
	architecture string
	init         journal.Digest
	// held is set when the broker runs an earlier release than the pinned
	// one; rolling it is not implemented yet.
	held bool
}

// provision creates the member's broker on first use and keeps it running:
//
//  1. Import the pinned release on the member, at the member's own address,
//     for the member's architecture, and create the broker stopped, with its
//     control, state, socket and TLS volumes on that member.
//  2. Before the first start, read the init executable of the member's
//     platform from the never-started broker, stage it on the member's
//     wrapper volume and record its digest on the broker.
//  3. Stage the issued control credentials on the TLS volume, then start.
//
// A renewal of either control identity restarts the broker on new files; its
// new session receives policy and material before any bound start.
func (s *memberBrokers) provision(ctx context.Context, b *memberBroker, w *incusapi.Writer, release memberRelease) (*boundLauncher, memberBrokerState, error) {
	var observed memberBrokerState
	owner, name := s.cfg.deployment, b.instanceName()
	if !memberBrokerName.MatchString(name[len(memberBrokerPrefix):]) || len(name) > 63 {
		return nil, observed, errors.New("member name cannot name a broker instance")
	}
	listen, ip, err := originAddress(b.origin)
	if err != nil {
		return nil, observed, err
	}
	creds, err := brokercontrol.IssueMemberCredentials(ctx, s.issuer, s.cfg.deployment, b.member.ID, b.epoch, b.origin)
	if err != nil {
		return nil, observed, err
	}
	files := newTLSFiles(creds)
	if err := s.rotateReconciler(creds); err != nil {
		return nil, observed, err
	}
	live, etag, err := w.GetInstance(ctx, name)
	if api.StatusErrorCheck(err, http.StatusNotFound) {
		if err := s.create(ctx, b, w, release, listen, ip, files); err != nil {
			return nil, observed, err
		}
		live, etag, err = w.GetInstance(ctx, name)
	}
	if err != nil {
		return nil, observed, err
	}
	if live == nil || live.Name != name || live.Type != string(api.InstanceTypeContainer) ||
		live.Config[incusapi.BootstrapOwnerKey] != owner.String() || live.Config[incusapi.BootstrapIdentityKey] == "" {
		return nil, observed, errors.New("member broker instance is not owned by this reconciler")
	}
	uid, uidErr := strconv.ParseUint(live.Config["oci.uid"], 10, 32)
	gid, gidErr := strconv.ParseUint(live.Config["oci.gid"], 10, 32)
	if uidErr != nil || gidErr != nil || uid == 0 || gid == 0 {
		return nil, observed, errors.New("member broker does not run as a non-root user")
	}
	fingerprint, err := s.importRelease(ctx, b, w, release)
	if err != nil {
		return nil, observed, err
	}
	observed.release, observed.architecture = live.Config["volatile.base_image"], w.Architecture()
	observed.held = observed.release != fingerprint
	b.mu.Lock()
	prepared := b.prepared
	b.mu.Unlock()
	digest := journal.Digest(live.Config[memberBrokerInitKey])
	volumes := prepared.volumes
	if prepared.writer != w || prepared.instance != live.Config["volatile.uuid"] || digest == "" || prepared.init != digest {
		if volumes, digest, err = s.memberInit(ctx, b, w, live, fingerprint, uint32(uid), uint32(gid)); err != nil {
			return nil, observed, err
		}
		prepared = preparedMember{writer: w, instance: live.Config["volatile.uuid"], init: digest, volumes: volumes}
	}
	observed.init = digest
	if prepared.tls != files.directory {
		if err := s.stageTLS(ctx, w, files, uint32(uid), uint32(gid)); err != nil {
			return nil, observed, err
		}
		prepared.tls = files.directory
	}
	b.mu.Lock()
	b.prepared = prepared
	b.mu.Unlock()
	// Reread: recording the init digest changed the instance.
	if live, etag, err = w.GetInstance(ctx, name); err != nil {
		return nil, observed, err
	}
	entrypoint := shellquote.Join(b.args(s.cfg.deployment, listen, files)...)
	if live.Config["oci.entrypoint"] != entrypoint {
		if live.StatusCode == api.Running {
			if err := settled(ctx, w)(w.ChangePower(ctx, name, "stop")); err != nil {
				return nil, observed, err
			}
			if live, etag, err = w.GetInstance(ctx, name); err != nil {
				return nil, observed, err
			}
		}
		put := live.Writable()
		put.Config = maps.Clone(put.Config)
		put.Config["oci.entrypoint"] = entrypoint
		if err := settled(ctx, w)(w.UpdateInstance(ctx, name, etag, put)); err != nil {
			return nil, observed, err
		}
		if live, _, err = w.GetInstance(ctx, name); err != nil {
			return nil, observed, err
		}
	}
	// The running broker serves the staged generation now: accept its leaf
	// only. A rotation overlap is ADR-041 stage 2.
	b.mu.Lock()
	pin := b.pin
	b.mu.Unlock()
	if pin != creds.Peer.Pins[0] {
		if err := s.clients.RotateMemberPins(b.member.ID, creds.Peer.Pins); err != nil {
			return nil, observed, err
		}
		b.mu.Lock()
		b.pin = creds.Peer.Pins[0]
		b.mu.Unlock()
	}
	if live.StatusCode != api.Running {
		for _, target := range []string{memberBrokerControlTarget, memberBrokerStateTarget, memberBrokerSocketTarget, memberBrokerTLSTarget} {
			if err := w.EnsureBootstrapGuestMount(ctx, name, target); err != nil {
				return nil, observed, err
			}
		}
		if err := settled(ctx, w)(w.ChangePower(ctx, name, "start")); err != nil {
			return nil, observed, err
		}
	}
	return &boundLauncher{native: w, volumes: volumes, rpc: b.rpc, epoch: b.epoch, options: s.cfg.options,
		material: b.material, member: b.member.ID}, observed, nil
}

// rotateReconciler presents a renewed reconciler identity to every member
// broker. Brokers pin the reconciler leaf, so each restarts on files that
// name the new pin.
func (s *memberBrokers) rotateReconciler(creds brokercontrol.MemberCredentials) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	leaf := creds.Reconciler.Certificate[0]
	if slices.Equal(s.reconciler, leaf) {
		return nil
	}
	if err := s.clients.RotateReconcilerIdentity(creds.Reconciler, creds.Roots); err != nil {
		return err
	}
	s.reconciler = slices.Clone(leaf)
	return nil
}

// settled completes one native operation submitted through w.
func settled(ctx context.Context, w *incusapi.Writer) func(uuid.UUID, error) error {
	return func(id uuid.UUID, err error) error {
		if err != nil {
			return err
		}
		if id == uuid.Nil {
			return nil
		}
		op, err := w.WaitOperation(ctx, id)
		if err != nil {
			return err
		}
		if op.StatusCode != api.Success {
			return fmt.Errorf("native operation %s: %s", op.StatusCode, op.Err)
		}
		return nil
	}
}

// importRelease imports the pinned release on the member for its own
// architecture. Incus imports at the member that receives the request, so the
// member's writer sends it. The fingerprint is cached per release.
func (s *memberBrokers) importRelease(ctx context.Context, b *memberBroker, w *incusapi.Writer, release memberRelease) (string, error) {
	b.mu.Lock()
	fingerprint, ok := b.release[release.source.Alias]
	b.mu.Unlock()
	if ok {
		return fingerprint, nil
	}
	fingerprint, err := w.ImportOCIImage(ctx, release.source, w.Architecture(), true)
	if err != nil {
		return "", fmt.Errorf("import the pinned release on member %s: %w", b.member.Name, err)
	}
	b.mu.Lock()
	b.release[release.source.Alias] = fingerprint
	b.mu.Unlock()
	return fingerprint, nil
}

// create imports the release and creates the stopped broker with its
// volumes. Nothing starts here.
func (s *memberBrokers) create(ctx context.Context, b *memberBroker, w *incusapi.Writer, release memberRelease, listen string, ip net.IP, files tlsFiles) error {
	if release.network == "" {
		return errors.New("the broker role declares no network for member brokers")
	}
	fingerprint, err := s.importRelease(ctx, b, w, release)
	if err != nil {
		return err
	}
	process, err := w.OCIImageProcess(ctx, fingerprint)
	if err != nil || process.User.UID == 0 || process.User.GID == 0 {
		return errors.New("member broker release has no verifiable non-root user")
	}
	uid, gid := process.User.UID, process.User.GID
	pool, owner := s.cfg.launch.Pool, s.cfg.deployment
	if err := w.EnsureLaunchVolumes(ctx, pool, owner, s.cfg.identity, []incusapi.LaunchVolume{
		{Name: memberBrokerControlVolume, UID: uid, GID: gid, Mode: 0700},
		{Name: memberBrokerStateVolume, UID: uid, GID: gid, Mode: 0700},
		{Name: memberBrokerTLSVolume, UID: uid, GID: gid, Mode: 0700},
		// The socket volume belongs to the broker, as PrepareMember later
		// verifies; Incus needs every mounted volume before the create.
		{Name: s.cfg.launch.Sockets, UID: uid, GID: gid, Mode: 0700},
	}); err != nil {
		return err
	}
	state, err := w.RetainedBootstrapVolume(ctx, pool, memberBrokerStateVolume, owner)
	if err == nil {
		err = state.Directory(ctx, "/private", uid, gid, 0700)
	}
	if err != nil {
		return fmt.Errorf("prepare member broker state: %w", err)
	}
	disk := func(volume, target, readOnly string) map[string]string {
		return map[string]string{"type": "disk", "pool": pool, "source": volume, "path": target, "readonly": readOnly}
	}
	config := process.Defaults()
	delete(config, "oci.cwd")
	config["security.idmap.isolated"] = "true"
	config["boot.autostart"] = "true"
	config[incusapi.BootstrapOwnerKey] = owner.String()
	config[incusapi.BootstrapIdentityKey] = s.cfg.identity
	config["oci.entrypoint"] = shellquote.Join(b.args(s.cfg.deployment, listen, files)...)
	request := api.InstancesPost{
		Name: b.instanceName(), Type: api.InstanceTypeContainer,
		Source: api.InstanceSource{Type: "image", Fingerprint: fingerprint},
		InstancePut: api.InstancePut{
			Profiles: []string{},
			Config:   config,
			Devices: map[string]map[string]string{
				"eth0":                    {"type": "nic", "network": release.network, "name": "eth0", "ipv4.address": ip.String()},
				memberBrokerControlVolume: disk(memberBrokerControlVolume, memberBrokerControlTarget, "false"),
				memberBrokerStateVolume:   disk(memberBrokerStateVolume, memberBrokerStateTarget, "false"),
				s.cfg.launch.Sockets:      disk(s.cfg.launch.Sockets, memberBrokerSocketTarget, "false"),
				memberBrokerTLSVolume:     disk(memberBrokerTLSVolume, memberBrokerTLSTarget, "true"),
			},
		},
	}
	if ip.To4() == nil {
		eth := request.Devices["eth0"]
		delete(eth, "ipv4.address")
		eth["ipv6.address"] = ip.String()
	}
	return settled(ctx, w)(w.CreateInstance(ctx, request))
}

// memberInit returns the member's launch volumes with the verified init
// executable of its platform. Before the broker's first start it reads that
// executable from the never-started broker, stages it on the member's
// wrapper volume and records its digest on the broker; afterwards it reads
// the staged bytes back under the recorded digest.
func (s *memberBrokers) memberInit(ctx context.Context, b *memberBroker, w *incusapi.Writer, live *api.Instance,
	fingerprint string, uid, gid uint32,
) (*reconcile.LaunchVolumes, journal.Digest, error) {
	owner := s.cfg.deployment
	cfg := s.cfg.launch
	cfg.Init = make(map[string]*reconcile.InitPayload)
	digest := journal.Digest(live.Config[memberBrokerInitKey])
	if digest == "" {
		architecture, binary, err := w.ReadReleaseInit(ctx, live.Name, owner, fingerprint)
		if err != nil {
			return nil, "", fmt.Errorf("read the init executable from the never-started broker on %s: %w", b.member.Name, err)
		}
		cfg.Init[architecture] = &reconcile.InitPayload{Owner: owner, Binary: binary}
		volumes, err := reconcile.OpenMemberLaunchVolumes(cfg, w, s.cfg.localMember)
		if err != nil {
			return nil, "", err
		}
		if err := volumes.PrepareMember(ctx, s.cfg.identity, uid, gid); err != nil {
			return nil, "", err
		}
		if digest, err = volumes.StageMemberInit(ctx); err != nil {
			return nil, "", err
		}
		current, etag, err := w.GetInstance(ctx, live.Name)
		if err != nil {
			return nil, "", err
		}
		if current.Config["volatile.uuid"] != live.Config["volatile.uuid"] || current.StatusCode != api.Stopped {
			return nil, "", errors.New("member broker changed while its init was read")
		}
		put := current.Writable()
		put.Config = maps.Clone(put.Config)
		put.Config[memberBrokerInitKey] = string(digest)
		if err := settled(ctx, w)(w.UpdateInstance(ctx, live.Name, etag, put)); err != nil {
			return nil, "", err
		}
		return volumes, digest, nil
	}
	payload, err := reconcile.RecoverMemberInit(ctx, cfg, w, owner, digest)
	if err != nil {
		return nil, "", fmt.Errorf("read back the staged init executable on %s: %w", b.member.Name, err)
	}
	cfg.Init[w.Architecture()] = payload
	volumes, err := reconcile.OpenMemberLaunchVolumes(cfg, w, s.cfg.localMember)
	if err != nil {
		return nil, "", err
	}
	if err := volumes.PrepareMember(ctx, s.cfg.identity, uid, gid); err != nil {
		return nil, "", err
	}
	return volumes, digest, nil
}

// stageTLS writes one generation of the broker's control credentials, owned
// by the broker and readable only by it.
func (s *memberBrokers) stageTLS(ctx context.Context, w *incusapi.Writer, files tlsFiles, uid, gid uint32) error {
	volume, err := w.RetainedBootstrapVolume(ctx, s.cfg.launch.Pool, memberBrokerTLSVolume, s.cfg.deployment)
	if err != nil {
		return fmt.Errorf("member broker TLS volume: %w", err)
	}
	if err := volume.AppendDirectory(ctx, files.directory); err != nil {
		return fmt.Errorf("member broker TLS directory: %w", err)
	}
	for name, data := range map[string][]byte{"chain.pem": files.chain, "key.pem": files.key, "ca.pem": files.bundle} {
		if err := volume.Publish(ctx, files.directory+"/"+name, uid, gid, 0400, data); err != nil {
			return fmt.Errorf("stage member broker %s: %w", name, err)
		}
	}
	return nil
}
