package engine

import (
	"context"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"sync"
	"time"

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
// creates and owns it through that member's writer and reaches it over its
// private TCP control endpoint. Both sides authenticate with mutually pinned
// self-signed certificates exchanged through the Incus file API (ADR-042):
// the broker creates its key once on its state volume and publishes its
// certificate on its exchange volume, and the reconciler writes its own pin
// there before the broker's first start. Its name carries the management
// prefix, so no manifest can declare, adopt or prune it.
const (
	memberBrokerPrefix = "ops-broker-"
	// memberBrokerInitKey records, before the broker's first start, the
	// digest of the init executable read from the never-started broker. A
	// restarted reconciler finds the same bytes on the member's wrapper
	// volume under that digest. Only the Incus API writes instance config.
	memberBrokerInitKey = "user.incus-ops.init-digest"

	memberBrokerControlVolume = "ops-broker-control"
	memberBrokerStateVolume   = "ops-broker-state"
	// memberBrokerTLSVolume is the exchange volume: the reconciler writes
	// its pin under /reconciler, the broker its certificate under /broker.
	memberBrokerTLSVolume = "ops-broker-tls"

	memberBrokerControlTarget = "/ops-broker-control"
	memberBrokerStateTarget   = "/ops-state"
	memberBrokerSocketTarget  = "/ops-socket"
	memberBrokerTLSTarget     = "/ops-broker-tls"

	// The broker's key stays in this directory of its state volume; the
	// reconciler creates the directory and never reads it.
	memberBrokerKeyDir = "/control"
	memberBrokerKey    = memberBrokerKeyDir + "/key.pem"
	// memberBrokerCert is the broker's published certificate (mode 0644)
	// and memberReconcilerPins the reconciler pin file (root, 0444).
	memberBrokerCertDir     = "/broker"
	memberBrokerCert        = memberBrokerCertDir + "/cert.pem"
	memberReconcilerDir     = "/reconciler"
	memberReconcilerPins    = memberReconcilerDir + "/pins"
	memberBrokerCertMode    = 0o644
	memberReconcilerPinMode = 0o444
	// memberBrokerCertWait bounds how long a round waits for a broker it
	// just started to publish its certificate.
	memberBrokerCertWait = 15 * time.Second
)

var (
	// errMemberBroker holds a secret-bound workload while its member's
	// broker is not created, started, acknowledged or holding material yet.
	errMemberBroker = errors.New("member broker is not ready")
	// errMemberBrokerPin: the broker of this incarnation has not published
	// its certificate yet, so the reconciler accepts no broker there.
	errMemberBrokerPin = errors.New("member broker certificate is not published yet")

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
	// logLevel is the declared log level of the management roles.
	logLevel string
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
	// pin is the broker incarnation and certificate pin the member client
	// currently accepts, as the journal records it; zero accepts none.
	pin journal.BrokerPin
	// prepared avoids rereading the init executable and rewriting the pin
	// file every round: it holds the launch volumes prepared for one broker
	// incarnation through one writer, and the reconciler pin staged there.
	prepared preparedMember
}

type preparedMember struct {
	writer     *incusapi.Writer
	instance   string
	init       journal.Digest
	volumes    *reconcile.LaunchVolumes
	reconciler brokercontrol.PeerPin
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
	clients *brokercontrol.MemberClients
	members *memberDispatch
	store   *journal.Journal
	byID    map[string]*memberBroker
	// reconciler is the pin of the reconciler's self-signed client
	// certificate, which every broker's pin file names.
	reconciler brokercontrol.PeerPin
	// certWait bounds the wait for a just-started broker's certificate.
	certWait time.Duration
}

// newMemberBrokers binds one pinned client per enrollment of the cluster
// configuration and prepares material delivery for each. identity is the
// reconciler's self-signed client identity. A broker pinned in the journal
// is accepted again at once; a broker without a pin is accepted only after
// the reconciler read the certificate it published. The pin of any
// enrollment without a broker here is deleted: unenrolling a member revokes
// its broker before the first connection.
func newMemberBrokers(ctx context.Context, cfg memberBrokerConfig, identity tls.Certificate, cluster *ClusterConfig,
	members *memberDispatch, store *journal.Journal, retention *bindingRetention,
) (*memberBrokers, error) {
	if len(identity.Certificate) != 1 {
		return nil, errors.New("member brokers need the reconciler's self-signed control identity")
	}
	set := &memberBrokers{cfg: cfg, members: members, store: store, byID: make(map[string]*memberBroker),
		reconciler: brokercontrol.PinOf(identity.Certificate[0]), certWait: memberBrokerCertWait}
	pinned, err := store.BrokerPins(ctx)
	if err != nil {
		return nil, err
	}
	var peers []brokercontrol.MemberPeer
	for _, member := range cluster.Members {
		if member.Name == cluster.StandaloneMember {
			continue
		}
		// Only an enrollment of this deployment that the journal opened
		// with gets a broker.
		if enrolled, ok := store.EnrolledMember(member.Enrollment); !ok || enrolled.Name != member.Name ||
			member.Broker.Enrollment != member.Enrollment || member.Broker.Deployment != cfg.deployment {
			return nil, fmt.Errorf("cluster member %s is not enrolled for a broker of this deployment", member.Name)
		}
		peer := brokercontrol.MemberPeer{Deployment: cfg.deployment, Enrollment: member.Enrollment, Epoch: member.Broker.Epoch, Origin: member.Broker.Origin}
		record, ok := pinned[member.Enrollment]
		if ok {
			pin, err := peerPin(record.Certificate)
			if err != nil {
				return nil, fmt.Errorf("broker pin of cluster member %s: %w", member.Name, err)
			}
			peer.Pins = []brokercontrol.PeerPin{pin}
		}
		peers = append(peers, peer)
		set.byID[member.Enrollment.String()] = &memberBroker{
			member:   manifest.MemberEnrollment{Name: member.Name, ID: member.Enrollment},
			epoch:    member.Broker.Epoch,
			origin:   member.Broker.Origin,
			material: retention.delivery(member.Enrollment.String()),
			release:  make(map[string]string),
			pin:      record,
		}
	}
	for id := range pinned {
		if set.byID[id.String()] == nil {
			if err := store.DeleteBrokerPin(ctx, id); err != nil {
				return nil, err
			}
		}
	}
	if len(peers) == 0 {
		return nil, nil
	}
	clients, err := brokercontrol.NewPinnedMemberClients(cfg.deployment, identity, peers)
	if err != nil {
		return nil, err
	}
	set.clients = clients
	for id, broker := range set.byID {
		broker.rpc, err = clients.ForMember(uuid.MustParse(id))
		if err != nil {
			clients.Close()
			return nil, err
		}
	}
	return set, nil
}

func peerPin(digest journal.Digest) (brokercontrol.PeerPin, error) {
	var pin brokercontrol.PeerPin
	if n, err := hex.Decode(pin[:], []byte(digest)); err != nil || n != len(pin) || pin == (brokercontrol.PeerPin{}) {
		return brokercontrol.PeerPin{}, errors.New("invalid broker certificate pin")
	}
	return pin, nil
}

// unenroll revokes a member's broker at once: its client accepts no broker
// from now on and the journal forgets the pin.
func (s *memberBrokers) unenroll(ctx context.Context, id uuid.UUID) error {
	if b := s.broker(id.String()); b != nil {
		if err := s.clients.RotateMemberPins(id, nil); err != nil {
			return err
		}
		b.mu.Lock()
		b.pin = journal.BrokerPin{}
		b.mu.Unlock()
	}
	return s.store.DeleteBrokerPin(ctx, id)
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
	release := memberRelease{source: api.InstanceSource{Type: source.Type, Server: source.Server, Protocol: source.Protocol, Alias: source.Alias},
		logLevel: g.logLevel()}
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

// args is the broker's command line, as bootstrap starts the original broker
// but with its own epoch, enrollment and self-signed pinned TCP control. It
// never changes for one broker, so nothing about trust restarts it.
func (b *memberBroker) args(deployment uuid.UUID, listen string) []string {
	return []string{incusapi.BootstrapBinary, "broker", "run",
		"-control-dir", memberBrokerControlTarget,
		"-state-dir", memberBrokerStateTarget + "/private",
		"-socket-dir", memberBrokerSocketTarget,
		"-epoch", b.epoch.String(), "-initialize-state",
		"-control-listen", listen,
		"-control-deployment", deployment.String(),
		"-control-member", b.member.ID.String(),
		"-control-self-signed-key", memberBrokerStateTarget + memberBrokerKey,
		"-control-self-signed-cert", memberBrokerTLSTarget + memberBrokerCert,
		"-control-reconciler-pins", memberBrokerTLSTarget + memberReconcilerPins,
	}
}

// memberBrokerState is what provisioning observed, for status.
type memberBrokerState struct {
	release      string
	architecture string
	init         journal.Digest
	// held is set when the broker runs an earlier release than the pinned
	// one and could not be rolled yet.
	held bool
}

// provision creates the member's broker on first use and keeps it running:
//
//  1. Import the pinned release on the member, at the member's own address,
//     for the member's architecture, and create the broker stopped, with its
//     control, state, socket and exchange volumes on that member.
//  2. Before the first start, read the init executable of the member's
//     platform from the never-started broker, stage it on the member's
//     wrapper volume and record its digest on the broker.
//  3. Write the reconciler's pin on the exchange volume, then start. The
//     broker creates its key and publishes its certificate; the reconciler
//     reads it through the file API once per broker incarnation, records
//     the pin in the journal and accepts that broker only.
//
// The reconciler pin file is rewritten whenever the reconciler's identity
// changed, before the next connection to that broker.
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
	live, _, err := w.GetInstance(ctx, name)
	if api.StatusErrorCheck(err, http.StatusNotFound) {
		if err := s.create(ctx, b, w, release, listen, ip); err != nil {
			return nil, observed, err
		}
		live, _, err = w.GetInstance(ctx, name)
	}
	// The ETag is read again right before each update below.
	var etag string
	if err != nil {
		return nil, observed, err
	}
	if live == nil || live.Name != name || live.Type != string(api.InstanceTypeContainer) ||
		live.Config[incusapi.BootstrapOwnerKey] != owner.String() || live.Config[incusapi.BootstrapIdentityKey] == "" {
		return nil, observed, errors.New("member broker instance is not owned by this reconciler")
	}
	fingerprint, err := s.importRelease(ctx, b, w, release)
	if err != nil {
		return nil, observed, err
	}
	observed.release, observed.architecture = live.Config["volatile.base_image"], w.Architecture()
	observed.held = observed.release != fingerprint
	if observed.held {
		if live, err = s.replace(ctx, b, w, release, live, listen, ip); err != nil {
			return nil, observed, fmt.Errorf("roll member broker %s to the pinned release: %w", b.member.Name, err)
		}
		observed.release = live.Config["volatile.base_image"]
		observed.held = observed.release != fingerprint
	}
	incarnation, err := uuid.Parse(live.Config["volatile.uuid"])
	if err != nil || incarnation == uuid.Nil {
		return nil, observed, errors.New("member broker has no incarnation")
	}
	uid, uidErr := strconv.ParseUint(live.Config["oci.uid"], 10, 32)
	gid, gidErr := strconv.ParseUint(live.Config["oci.gid"], 10, 32)
	if uidErr != nil || gidErr != nil || uid == 0 || gid == 0 {
		return nil, observed, errors.New("member broker does not run as a non-root user")
	}
	b.mu.Lock()
	prepared := b.prepared
	b.mu.Unlock()
	digest := journal.Digest(live.Config[memberBrokerInitKey])
	volumes := prepared.volumes
	if prepared.writer != w || prepared.instance != incarnation.String() || digest == "" || prepared.init != digest {
		if volumes, digest, err = s.memberInit(ctx, b, w, live, fingerprint, uint32(uid), uint32(gid)); err != nil {
			return nil, observed, err
		}
		prepared = preparedMember{writer: w, instance: incarnation.String(), init: digest, volumes: volumes}
	}
	observed.init = digest
	exchange, err := w.RetainedBootstrapVolume(ctx, s.cfg.launch.Pool, memberBrokerTLSVolume, owner)
	if err != nil {
		return nil, observed, fmt.Errorf("member broker exchange volume: %w", err)
	}
	if prepared.reconciler != s.reconciler {
		// Root-owned and read-only to the broker, so the broker cannot
		// choose whom it trusts.
		if err := exchange.Replace(ctx, memberReconcilerPins, 0, 0, memberReconcilerPinMode,
			brokercontrol.EncodePins([]brokercontrol.PeerPin{s.reconciler})); err != nil {
			return nil, observed, fmt.Errorf("stage the reconciler pin for member broker %s: %w", b.member.Name, err)
		}
		prepared.reconciler = s.reconciler
	}
	b.mu.Lock()
	b.prepared = prepared
	b.mu.Unlock()
	// Reread: recording the init digest changed the instance.
	if live, etag, err = w.GetInstance(ctx, name); err != nil {
		return nil, observed, err
	}
	entrypoint := shellquote.Join(b.args(s.cfg.deployment, listen)...)
	if live.Config["oci.entrypoint"] != entrypoint || logLevelDiffers(live.Config, release.logLevel) {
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
		put.Config = withLogLevel(put.Config, release.logLevel)
		if err := settled(ctx, w)(w.UpdateInstance(ctx, name, etag, put)); err != nil {
			return nil, observed, err
		}
		if live, _, err = w.GetInstance(ctx, name); err != nil {
			return nil, observed, err
		}
	}
	b.mu.Lock()
	known := b.pin.Incarnation == incarnation
	b.mu.Unlock()
	if !known {
		// Another incarnation's pin never stands in for this one.
		if err := s.acceptPin(b, journal.BrokerPin{}); err != nil {
			return nil, observed, err
		}
	}
	started := false
	if live.StatusCode != api.Running {
		if !known {
			// A certificate left from an earlier incarnation on kept
			// volumes is not this broker's word: only what the broker
			// publishes after this start is read.
			if err := exchange.Remove(ctx, memberBrokerCert); err != nil {
				return nil, observed, err
			}
		}
		for _, target := range []string{memberBrokerControlTarget, memberBrokerStateTarget, memberBrokerSocketTarget, memberBrokerTLSTarget} {
			if err := w.EnsureBootstrapGuestMount(ctx, name, target); err != nil {
				return nil, observed, err
			}
		}
		if err := settled(ctx, w)(w.ChangePower(ctx, name, "start")); err != nil {
			return nil, observed, err
		}
		started = true
	}
	if !known {
		pin, err := s.readBrokerPin(ctx, b, exchange, uint32(uid), uint32(gid), started)
		if err != nil {
			return nil, observed, err
		}
		record := journal.BrokerPin{Incarnation: incarnation, Certificate: journal.Digest(hex.EncodeToString(pin[:]))}
		if err := s.store.RecordBrokerPin(ctx, b.member.ID, record); err != nil {
			return nil, observed, err
		}
		if err := s.acceptPin(b, record); err != nil {
			return nil, observed, err
		}
	}
	return &boundLauncher{native: w, volumes: volumes, rpc: b.rpc, epoch: b.epoch, options: s.cfg.options,
		material: b.material, member: b.member.ID}, observed, nil
}

// acceptPin makes the member client accept exactly the broker of record, or
// no broker for a zero record.
func (s *memberBrokers) acceptPin(b *memberBroker, record journal.BrokerPin) error {
	var pins []brokercontrol.PeerPin
	if record != (journal.BrokerPin{}) {
		pin, err := peerPin(record.Certificate)
		if err != nil {
			return err
		}
		pins = []brokercontrol.PeerPin{pin}
	}
	if err := s.clients.RotateMemberPins(b.member.ID, pins); err != nil {
		return err
	}
	b.mu.Lock()
	b.pin = record
	b.mu.Unlock()
	return nil
}

// readBrokerPin reads the certificate the broker published on its exchange
// volume through the Incus API and returns its pin. The file API is
// authenticated and reaches exactly this reconciler's owned volume on the
// member, so what it returns is the broker's own publication. After a start
// it waits briefly for the broker to publish.
func (s *memberBrokers) readBrokerPin(ctx context.Context, b *memberBroker, exchange incusapi.BootstrapVolume, uid, gid uint32, wait bool) (brokercontrol.PeerPin, error) {
	id := brokercontrol.BrokerIdentity(s.cfg.deployment, b.member.ID)
	deadline := time.Now().Add(s.certWait)
	for {
		data, err := exchange.Read(ctx, memberBrokerCert, uid, gid, memberBrokerCertMode, brokercontrol.MaxControlFile)
		if err == nil {
			pin, err := brokercontrol.PinnedCertificate(id, data)
			if err != nil {
				return brokercontrol.PeerPin{}, fmt.Errorf("member broker %s: %w", b.member.Name, err)
			}
			return pin, nil
		}
		if !api.StatusErrorCheck(err, http.StatusNotFound) {
			return brokercontrol.PeerPin{}, err
		}
		if !wait || time.Now().After(deadline) {
			return brokercontrol.PeerPin{}, errMemberBrokerPin
		}
		select {
		case <-ctx.Done():
			return brokercontrol.PeerPin{}, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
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

// replace rolls the broker to the pinned release: it stops and removes the
// instance and creates it again from that release. The volumes stay, and with
// them the broker's key and state; the new incarnation goes through the init
// read and the pin exchange of a first start.
func (s *memberBrokers) replace(ctx context.Context, b *memberBroker, w *incusapi.Writer, release memberRelease,
	live *api.Instance, listen string, ip net.IP,
) (*api.Instance, error) {
	name := live.Name
	if live.StatusCode != api.Stopped {
		if err := settled(ctx, w)(w.ChangePower(ctx, name, "stop")); err != nil {
			return nil, err
		}
	}
	if err := settled(ctx, w)(w.RemoveMemberBroker(ctx, name, s.cfg.deployment)); err != nil {
		return nil, err
	}
	b.mu.Lock()
	b.prepared = preparedMember{}
	b.mu.Unlock()
	if err := s.create(ctx, b, w, release, listen, ip); err != nil {
		return nil, err
	}
	replaced, _, err := w.GetInstance(ctx, name)
	return replaced, err
}

// create imports the release and creates the stopped broker with its
// volumes. Nothing starts here.
func (s *memberBrokers) create(ctx context.Context, b *memberBroker, w *incusapi.Writer, release memberRelease, listen string, ip net.IP) error {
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
	if err == nil {
		err = state.Directory(ctx, memberBrokerKeyDir, uid, gid, 0700)
	}
	if err != nil {
		return fmt.Errorf("prepare member broker state: %w", err)
	}
	// The exchange volume: the broker publishes its certificate in its own
	// directory and reads the reconciler's pins from a root-owned one.
	exchange, err := w.RetainedBootstrapVolume(ctx, pool, memberBrokerTLSVolume, owner)
	if err == nil {
		err = exchange.Directory(ctx, memberBrokerCertDir, uid, gid, 0700)
	}
	if err == nil {
		err = exchange.AppendDirectory(ctx, memberReconcilerDir)
	}
	if err != nil {
		return fmt.Errorf("prepare member broker exchange volume: %w", err)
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
	config["oci.entrypoint"] = shellquote.Join(b.args(s.cfg.deployment, listen)...)
	config = withLogLevel(config, release.logLevel)
	request := api.InstancesPost{
		Name: b.instanceName(), Type: api.InstanceTypeContainer,
		Source: api.InstanceSource{Type: "image", Fingerprint: fingerprint},
		InstancePut: api.InstancePut{
			Profiles: []string{},
			Config:   config,
			Devices: map[string]map[string]string{
				// No profile is inherited, so the root disk is explicit.
				"root":                    {"type": "disk", "path": "/", "pool": pool},
				"eth0":                    {"type": "nic", "network": release.network, "name": "eth0", "ipv4.address": ip.String()},
				memberBrokerControlVolume: disk(memberBrokerControlVolume, memberBrokerControlTarget, "false"),
				memberBrokerStateVolume:   disk(memberBrokerStateVolume, memberBrokerStateTarget, "false"),
				s.cfg.launch.Sockets:      disk(s.cfg.launch.Sockets, memberBrokerSocketTarget, "false"),
				memberBrokerTLSVolume:     disk(memberBrokerTLSVolume, memberBrokerTLSTarget, "false"),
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
