package engine

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	cosi "github.com/cosi-project/runtime/pkg/controller/runtime"
	"github.com/cosi-project/runtime/pkg/resource/typed"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/google/uuid"
	"github.com/kballard/go-shellquote"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/brokercontrol"
	pb "github.com/sphr2k/incus-ops/internal/brokercontrol/wire/v1"
	"github.com/sphr2k/incus-ops/internal/brokercontrol/wire/v1/controlpbconnect"
	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/incusapi/clusterfake"
	"github.com/sphr2k/incus-ops/internal/initartifact"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/material"
	"github.com/sphr2k/incus-ops/internal/observer"
	"github.com/sphr2k/incus-ops/internal/policy"
	"github.com/sphr2k/incus-ops/internal/reconcile"

	"go.uber.org/zap"
	zapobserver "go.uber.org/zap/zaptest/observer"
)

// memberTestBroker plays the broker on member B behind its private mTLS
// control endpoint: it accepts policy, acknowledges every binding and keeps
// pushed material for its session, as the real broker does.
type memberTestBroker struct {
	controlpbconnect.UnimplementedBrokerControlHandler
	scope brokercontrol.Scope

	mu       sync.Mutex
	hub      *brokercontrol.StatusHub
	session  uuid.UUID
	revision policy.Revision
	bindings []string
	resident map[string]brokercontrol.MaterialReadiness
	policies int
}

func newMemberTestBroker(scope brokercontrol.Scope) *memberTestBroker {
	b := &memberTestBroker{scope: scope}
	b.restart()
	return b
}

// restart starts a new session without policy or material, as a restarted
// broker reloads its accepted policy but not its RAM-only material.
func (b *memberTestBroker) restart() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.session = uuid.New()
	b.hub = brokercontrol.NewScopedStatusHub(b.session, b.scope)
	b.resident = map[string]brokercontrol.MaterialReadiness{}
	b.publish()
}

func (b *memberTestBroker) publish() {
	if !b.revision.Valid() {
		return
	}
	now := time.Now()
	b.hub.PublishWithMaterial(b.session, b.revision,
		policy.Ack{Version: policy.Version, Revision: b.revision, Ready: append([]string{}, b.bindings...), RefreshedAt: now},
		policy.RefreshReport{Revision: b.revision, Session: b.session, RefreshedAt: now}, nil, b.resident, now)
}

func (b *memberTestBroker) GetStatus(ctx context.Context, req *pb.StatusRequest) (*pb.BrokerStatus, error) {
	b.mu.Lock()
	b.publish()
	hub := b.hub
	b.mu.Unlock()
	return hub.GetStatus(ctx, req)
}

func (b *memberTestBroker) ApplyPolicy(_ context.Context, req *pb.PolicyRequest) (*pb.PolicyReceipt, error) {
	snapshot, err := policy.DecodeBundle(req.GetCanonicalBundle())
	if err != nil || !b.scope.Matches(req.GetScope()) {
		return nil, connect.NewError(connect.CodeInvalidArgument, "synthetic rejection")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.revision, b.bindings = snapshot.Revision, nil
	for _, binding := range snapshot.Bundle.Bindings {
		b.bindings = append(b.bindings, binding.ID)
	}
	b.policies++
	b.publish()
	return &pb.PolicyReceipt{Accepted: brokercontrol.Revision(snapshot.Revision)}, nil
}

func (b *memberTestBroker) PushMaterial(_ context.Context, req *pb.PushMaterialRequest) (*pb.PushMaterialReceipt, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if req.GetSession() != b.session.String() || !b.scope.Matches(req.GetScope()) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, "synthetic rejection")
	}
	if held, ok := b.resident[req.GetBinding()]; ok && held.Incarnation.String() == req.GetIncarnation() &&
		req.GetMaterialRevision() <= held.MaterialRevision {
		return nil, connect.NewError(connect.CodeFailedPrecondition, "stale material revision")
	}
	incarnation, _ := uuid.Parse(req.GetIncarnation())
	b.resident[req.GetBinding()] = brokercontrol.MaterialReadiness{
		Incarnation: incarnation, MaterialRevision: req.GetMaterialRevision(), MaterialGeneration: req.GetMaterialGeneration(),
		IssuedAt: time.Unix(0, req.GetIssuedAtUnixNano()), FreshUntil: time.Unix(0, req.GetFreshUntilUnixNano()), Ready: true,
	}
	b.publish()
	return &pb.PushMaterialReceipt{Revision: req.GetRevision(), Session: req.GetSession(), Binding: req.GetBinding(),
		MaterialGeneration: req.GetMaterialGeneration(), Accepted: true, Incarnation: req.GetIncarnation(),
		MaterialRevision: req.GetMaterialRevision(), Scope: b.scope.Proto()}, nil
}

// brokerHost plays what the real broker does at each start on member B
// (cmd/incus-ops-runtime broker run with -control-self-signed-*): it loads
// or creates its key on its own state volume, publishes the self-signed
// certificate derived from it on the exchange volume, and accepts the
// reconciler by the pin file the reconciler wrote there, reloaded on change.
type brokerHost struct {
	t          *testing.T
	fake       *clusterfake.Cluster
	deployment uuid.UUID
	member     uuid.UUID
	broker     *memberTestBroker
	trust      *brokercontrol.PeerTrust

	mu     sync.Mutex
	starts int
}

func (h *brokerHost) start(member, name string) {
	if member != "node-b" || name != brokerOnB {
		return
	}
	key := h.key()
	identity, certificate, err := brokercontrol.SelfSignedIdentity(brokercontrol.BrokerIdentity(h.deployment, h.member), key)
	if err != nil {
		h.t.Error(err)
		return
	}
	h.fake.SetVolumeFile("node-b", "local", incusapi.BrokerExchangeVolume, incusapi.BrokerCertPath,
		clusterfake.File{UID: testBrokerUID, GID: testBrokerUID, Mode: incusapi.BrokerCertMode, Data: certificate})
	if err := h.trust.UpdateIdentity(identity, nil); err != nil {
		h.t.Error(err)
	}
	h.broker.restart()
	h.mu.Lock()
	h.starts++
	h.mu.Unlock()
}

func (h *brokerHost) startCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.starts
}

// key reads the broker's key from its state volume or creates it there,
// mode 0600, as LoadOrCreateControlKey does in the guest.
func (h *brokerHost) key() ed25519.PrivateKey {
	if file, ok := h.fake.VolumeFile("node-b", "local", memberBrokerStateVolume, incusapi.BrokerControlKeyPath); ok {
		return ed25519.NewKeyFromSeed(file.Data)
	}
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		h.t.Fatal(err)
	}
	h.fake.SetVolumeFile("node-b", "local", memberBrokerStateVolume, incusapi.BrokerControlKeyPath,
		clusterfake.File{UID: testBrokerUID, GID: testBrokerUID, Mode: 0o600, Data: key.Seed()})
	return key
}

// reload applies the reconciler pin file of the exchange volume.
func (h *brokerHost) reload() {
	file, ok := h.fake.VolumeFile("node-b", "local", incusapi.BrokerExchangeVolume, incusapi.ReconcilerPinPath)
	var pins []brokercontrol.PeerPin
	if ok {
		pins, _ = brokercontrol.ParsePins(file.Data)
	}
	_ = h.trust.UpdatePins(pins)
}

func (b *memberTestBroker) currentSession() uuid.UUID {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.session
}

const (
	testRegistry   = "https://registry.example"
	testRelease    = "incus-ops@sha256:" + "1111111111111111111111111111111111111111111111111111111111111111"
	testWorkload   = "demo@sha256:" + "2222222222222222222222222222222222222222222222222222222222222222"
	testIdentity   = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	testBrokerUID  = 1000
	releaseOnB     = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	workloadOnB    = "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
	workloadOnA    = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	brokerOnB      = memberBrokerPrefix + "node-b"
	memberBInitHex = "synthetic aarch64 init from the pinned release"
)

var memberBInit = []byte(memberBInitHex)

// brokerCluster is a cluster-mode reconciler with node-a, the original
// member that keeps its own broker, and node-b, an aarch64 member whose
// broker this reconciler creates. Member B's broker is served by
// memberTestBroker at the enrollment's origin.
type brokerCluster struct {
	fake       *clusterfake.Cluster
	members    []manifest.MemberEnrollment
	cfg        Config
	queue      *clusterQueue
	brokers    *memberBrokers
	controller *memberBrokerController
	broker     *memberTestBroker
	host       *brokerHost
	// storage is the reconciler's retained certificate storage, which
	// holds its control key.
	storage   string
	journal   string
	authority *material.Authority
	retention *bindingRetention
}

func boundDoc(name, member string) string {
	return fmt.Sprintf(`{apiVersion: "incus-ops.io/v1alpha1", kind: Instance, metadata: {name: %s}, spec: {placement: {member: %s}, powerState: Running, `+
		`incus: {type: container, source: {type: image, protocol: oci, server: "%s", alias: "%s"}}}}`, name, member, testRegistry, testWorkload)
}

func plainDoc(name, member string) string {
	return fmt.Sprintf(`{apiVersion: "incus-ops.io/v1alpha1", kind: Instance, metadata: {name: %s}, spec: {placement: {member: %s}, powerState: Unmanaged, `+
		`incus: {type: container, source: {type: image, protocol: oci, server: "%s", alias: "%s"}}}}`, name, member, testRegistry, testWorkload)
}

func newBrokerCluster(t *testing.T, boundNames []string, docs ...string) *brokerCluster {
	t.Helper()
	ctx := t.Context()
	fake := clusterfake.New(t, "lab",
		clusterfake.MemberSpec{Name: "node-a", Architecture: "x86_64"},
		clusterfake.MemberSpec{Name: "node-b", Architecture: "aarch64"})
	digest := sha256.Sum256(memberBInit)
	fake.AddRelease("node-b", testRelease, clusterfake.Release{
		Image:   api.Image{Fingerprint: releaseOnB, Type: "container", Architecture: "aarch64", Properties: map[string]string{"type": "oci"}},
		Process: clusterfake.Process{Args: []string{incusapi.BootstrapBinary}, UID: testBrokerUID, GID: testBrokerUID},
		Files: map[string]clusterfake.File{
			initartifact.Path:       {Mode: 0755, Data: memberBInit},
			initartifact.DigestPath: {Mode: 0644, Data: []byte(hex.EncodeToString(digest[:]) + "\n")},
		},
	})
	for member, fingerprint := range map[string]string{"node-a": workloadOnA, "node-b": workloadOnB} {
		arch := map[string]string{"node-a": "x86_64", "node-b": "aarch64"}[member]
		fake.AddRelease(member, testWorkload, clusterfake.Release{
			Image:   api.Image{Fingerprint: fingerprint, Type: "container", Architecture: arch, Properties: map[string]string{"type": "oci"}},
			Process: clusterfake.Process{Args: []string{"/bin/app", "serve"}, UID: 2000, GID: 2000},
		})
	}
	var members []manifest.MemberEnrollment
	for _, name := range fake.Names() {
		members = append(members, manifest.MemberEnrollment{Name: name, ID: fake.Enrollment(name)})
	}

	controller := uuid.New()
	scope := brokercontrol.Scope{Deployment: controller, Member: members[1].ID}
	broker := newMemberTestBroker(scope)
	server := httptest.NewUnstartedServer(nil)
	t.Cleanup(server.Close)
	origin := "https://" + server.Listener.Addr().String()

	cluster := &ClusterConfig{StandaloneMember: "node-a", Members: []ClusterMember{
		{Name: "node-a", Enrollment: members[0].ID, Pools: []string{"local"}},
		{Name: "node-b", Enrollment: members[1].ID, Pools: []string{"local"}, Broker: brokercontrol.MemberPeer{
			Deployment: controller, Enrollment: members[1].ID, Epoch: uuid.New(), Origin: origin}},
	}}
	if err := cluster.ValidateMemberBrokers(controller); err != nil {
		t.Fatal(err)
	}
	cfg := Config{ControllerID: controller, Apply: true, AllowPower: true, Cluster: cluster, ManagementIdentity: testIdentity,
		Incus:    incusapi.Config{Endpoint: fake.Endpoint, Project: "lab", ServerCertPEM: fake.CertPEM, ClientCertPEM: fake.CertPEM, ClientKeyPEM: fake.KeyPEM},
		Observer: observer.Options{Pools: []string{"local"}}}
	r := &Runtime{}
	t.Cleanup(func() { _ = r.Close() })
	w, dispatch, _, err := r.connect(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	journalDir := t.TempDir()
	store, err := journal.InitializeCluster(ctx, filepath.Join(journalDir, "journal"), journal.Binding{Controller: controller, Server: uuid.New(), Source: uuid.New()}, members)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	var bound []manifest.Identity
	for _, name := range boundNames {
		bound = append(bound, instanceKey(name))
	}
	if _, err := store.ActivateDesiredSnapshot(ctx, journal.Revision{}, strings.Repeat("a", 40), clusterSet(t, docs...), bound); err != nil {
		t.Fatal(err)
	}
	source := &sourceController{store: store, project: "lab", pools: []string{"local"}, members: members}
	active, err := source.restore(ctx)
	if err != nil || active.graph == nil {
		t.Fatalf("restore: %v", err)
	}
	active.Fresh = true
	selector := testSecretBinding(t)
	for _, key := range bound {
		n := active.graph.nodes[nativeID(key)]
		n.binding, n.bound = selector(key), true
		active.graph.nodes[nativeID(key)] = n
	}
	// The accepted snapshot's broker role pins the release and network.
	arch := "x86_64"
	brokerRole := manifest.Instance{Metadata: manifest.Metadata{Project: "lab", Name: "ops-broker"}, Spec: manifest.InstanceSpec{
		Source:     &manifest.ImageSourceSpec{OCI: &manifest.OCIImageSource{Registry: testRegistry, Repository: "incus-ops", Digest: strings.TrimPrefix(testRelease, "incus-ops@")}},
		Incus:      manifest.InstanceFields{Architecture: &arch},
		NetworkRef: &manifest.NetworkReference{Kind: manifest.NetworkKind, Name: "ops-mesh"},
	}}
	active.graph.incusOps = &manifest.IncusOps{Metadata: manifest.Metadata{Project: "lab"},
		Spec: manifest.IncusOpsSpec{ReconcilerRef: manifest.NamedReference{Name: "ops-reconciler"}, BrokerRef: manifest.NamedReference{Name: "ops-broker"}}}
	active.graph.handedOff = true
	active.graph.nodes[nativeID(instanceKey("ops-broker"))] = node{key: instanceKey("ops-broker"), instance: &brokerRole}

	st := state.WrapCore(inmem.NewState())
	scopes := []observer.Scope{{Project: "lab", Kind: observer.ProfileType}}
	for _, member := range members {
		scopes = append(scopes, observer.Scope{Project: "lab", Kind: observer.InstanceType, Member: member.ID.String()},
			observer.Scope{Project: "lab", Kind: observer.VolumeType, Pool: "local", Member: member.ID.String()})
	}
	for _, scope := range scopes {
		if err := st.Create(ctx, observer.NewCoverage(observer.CoverageSpec{Scope: scope, Connected: true, Complete: true, LastSuccess: time.Now()})); err != nil {
			t.Fatal(err)
		}
	}
	profile := &observer.ObservedProfile{}
	key := observer.Key{Scope: observer.Scope{Project: "lab", Kind: observer.ProfileType}, Name: "default"}
	*profile.Metadata() = key.Pointer()
	profile.TypedSpec().Observation = observer.Observation{Key: key}
	if err := st.Create(ctx, profile); err != nil {
		t.Fatal(err)
	}

	storage := t.TempDir()
	identity, err := ReconcilerControlIdentity(storage, controller)
	if err != nil {
		t.Fatal(err)
	}
	authority, err := material.NewAuthority(material.Config{CredentialsDir: selectorCredentials(t),
		Doppler: material.DopplerReaderFunc(func(_ context.Context, _, _, _ string, keys []string) (map[string]string, error) {
			out := make(map[string]string, len(keys))
			for _, key := range keys {
				out[key] = "synthetic-token"
			}
			return out, nil
		})})
	if err != nil {
		t.Fatal(err)
	}
	retention := newBindingRetention(authority)
	options := reconcile.Options{AllowPower: true}
	brokers, err := newMemberBrokers(ctx, memberBrokerConfig{deployment: controller, identity: testIdentity,
		launch:      reconcile.LaunchConfig{Pool: "local", Wrapper: "ops-launch-wrapper", Contracts: "ops-launch-contracts", Sockets: "ops-sockets"},
		localMember: "node-a", options: options}, identity, cluster, dispatch, store, retention)
	if err != nil || brokers == nil {
		t.Fatalf("member brokers: %v", err)
	}
	t.Cleanup(brokers.Close)

	// Member B's broker listens before it ever started with a placeholder
	// identity and no pin: it accepts no reconciler until its first start
	// created its key and the reconciler's pin file names a reconciler.
	_, placeholder, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	unstarted, _, err := brokercontrol.SelfSignedIdentity(brokercontrol.BrokerIdentity(controller, members[1].ID), placeholder)
	if err != nil {
		t.Fatal(err)
	}
	trust, err := brokercontrol.NewPinnedPeerTrust(brokercontrol.BrokerIdentity(controller, members[1].ID), brokercontrol.ReconcilerIdentity(controller), unstarted, nil)
	if err != nil {
		t.Fatal(err)
	}
	host := &brokerHost{t: t, fake: fake, deployment: controller, member: members[1].ID, broker: broker, trust: trust}
	trust.SetReload(host.reload)
	fake.OnStart(host.start)
	server.Config.Handler = brokercontrol.TCPHandlerWithTrust(broker, trust)
	if server.TLS, err = brokercontrol.TCPTLSConfigWithTrust(trust); err != nil {
		t.Fatal(err)
	}
	server.StartTLS()

	q := newWorkQueue(cfg, st, store, w, dispatch)
	if err := q.buildAppliers(cfg, options); err != nil {
		t.Fatal(err)
	}
	stager, err := q.newApplier(q.stageGuard, options)
	if err != nil {
		t.Fatal(err)
	}
	q.stager, q.brokers = stager, brokers
	fake.Requests()
	return &brokerCluster{fake: fake, members: members, cfg: cfg, broker: broker, brokers: brokers, host: host,
		storage: storage, journal: journalDir, authority: authority, retention: retention,
		queue:      &clusterQueue{queue: q, st: st, store: store, runtime: r, active: active},
		controller: &memberBrokerController{brokers: brokers, st: st}}
}

// selectorCredentials is the reconciler's credential directory with one
// workload secret.
func selectorCredentials(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	tokens := filepath.Join(dir, "providers")
	if err := os.MkdirAll(tokens, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tokens, "doppler"), []byte("dp.st.synthetic"), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// testSecretBinding returns the binding a configuration with one secret
// environment variable compiles to.
func testSecretBinding(t *testing.T) func(manifest.Identity) *manifest.InstanceBinding {
	t.Helper()
	projection := policy.Projection{Source: policy.ProviderSource{Doppler: &policy.DopplerSource{Project: "fixture", Config: "dev", Provider: "doppler"}}, Key: "TOKEN"}
	return func(key manifest.Identity) *manifest.InstanceBinding {
		return &manifest.InstanceBinding{Project: key.Project, Instance: key.Name, Provider: policy.Doppler,
			Env: map[string]string{"TOKEN": projection.Selector()}, Outputs: map[string]policy.Projection{projection.Selector(): projection}}
	}
}

func (c *brokerCluster) memberB() *memberBroker { return c.brokers.byID[c.members[1].ID.String()] }

// sync runs one round of member B's broker controller, publishes its
// status like the controller does, and returns it.
func (c *brokerCluster) sync(t *testing.T) memberBrokerStatus {
	t.Helper()
	ctx := t.Context()
	if _, err := c.queue.st.Get(ctx, metadata(sourceType, sourceID)); state.IsNotFoundError(err) {
		if err := c.queue.st.Create(ctx, typed.NewResource[sourceSpec, sourceExtension](metadata(sourceType, sourceID), c.queue.active)); err != nil {
			t.Fatal(err)
		}
	}
	status, _ := c.controller.sync(ctx, c.memberB())
	id := c.members[1].ID.String()
	current := typed.NewResource[memberBrokerStatus, memberBrokerExtension](metadata(memberBrokerType, id), status)
	if existing, err := c.queue.st.Get(ctx, current.Metadata()); err == nil {
		current.Metadata().SetVersion(existing.Metadata().Version())
		if err := c.queue.st.Update(ctx, current); err != nil {
			t.Fatal(err)
		}
	} else if err := c.queue.st.Create(ctx, current); err != nil {
		t.Fatal(err)
	}
	return status
}

// reconcilerPin is the pin of the reconciler identity in c.storage.
func (c *brokerCluster) reconcilerPin(t *testing.T) brokercontrol.PeerPin {
	t.Helper()
	identity, err := ReconcilerControlIdentity(c.storage, c.cfg.ControllerID)
	if err != nil {
		t.Fatal(err)
	}
	return brokercontrol.PinOf(identity.Certificate[0])
}

// brokerPin is member B's broker pin as the journal records it.
func (c *brokerCluster) brokerPin(t *testing.T) journal.BrokerPin {
	t.Helper()
	pins, err := c.queue.store.BrokerPins(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return pins[c.members[1].ID]
}

// restartReconciler replaces the member brokers as a restarted reconciler
// with the control key in storage would build them.
func (c *brokerCluster) restartReconciler(t *testing.T, storage string) {
	t.Helper()
	identity, err := ReconcilerControlIdentity(storage, c.cfg.ControllerID)
	if err != nil {
		t.Fatal(err)
	}
	restarted, err := newMemberBrokers(t.Context(), c.brokers.cfg, identity, c.cfg.Cluster, c.brokers.members, c.brokers.store, newBindingRetention(c.authority))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restarted.Close)
	c.storage, c.brokers, c.controller.brokers, c.queue.queue.brokers = storage, restarted, restarted, restarted
	c.fake.Requests()
}

func derOf(t *testing.T, data []byte) []byte {
	t.Helper()
	block, _ := pem.Decode(data)
	if block == nil {
		t.Fatalf("not PEM: %q", data)
	}
	return block.Bytes
}

func requestIndex(requests []clusterfake.Request, match func(clusterfake.Request) bool) int {
	return slices.IndexFunc(requests, match)
}

func TestMemberBrokerIsCreatedOnItsMemberReadsInitAndExchangesPinsAroundItsFirstStart(t *testing.T) {
	c := newBrokerCluster(t, nil, plainDoc("plain-a", "node-a"))
	status := c.sync(t)
	if !status.Launched || status.Init != journal.Hash(memberBInit) || status.Architecture != "aarch64" || status.Release != releaseOnB {
		t.Fatalf("member B's broker was not launched from its own release: %+v", status)
	}
	requests := c.fake.Requests()
	for _, request := range requests {
		if strings.HasPrefix(request.Path, "/1.0/cluster/") || request.Method == http.MethodGet && request.Path == "/1.0/instances" ||
			request.Method == http.MethodGet && strings.HasPrefix(request.Path, "/1.0/storage-pools/local/volumes/custom") && request.Target == "" {
			continue
		}
		if request.Server != "node-b" {
			t.Fatalf("request %+v did not go to member B's own address", request)
		}
	}
	importAt := requestIndex(requests, func(r clusterfake.Request) bool { return r.Method == http.MethodPost && r.Path == "/1.0/images" })
	createAt := requestIndex(requests, func(r clusterfake.Request) bool { return r.Method == http.MethodPost && r.Path == "/1.0/instances" })
	initAt := requestIndex(requests, func(r clusterfake.Request) bool {
		return r.Path == "/1.0/instances/"+brokerOnB+"/files" && r.File == initartifact.Path
	})
	// Creating the volumes also uses SFTP; the pin write is the first SFTP
	// session on the exchange volume after the init read.
	pinsAt := -1
	for i, r := range requests {
		if i > initAt && initAt >= 0 && pinsAt < 0 && strings.HasSuffix(r.Path, "/"+incusapi.BrokerExchangeVolume+"/sftp") {
			pinsAt = i
		}
	}
	startAt := requestIndex(requests, func(r clusterfake.Request) bool {
		return r.Method == http.MethodPut && r.Path == "/1.0/instances/"+brokerOnB+"/state"
	})
	certAt := requestIndex(requests, func(r clusterfake.Request) bool {
		return r.Method == http.MethodGet && strings.HasSuffix(r.Path, "/"+incusapi.BrokerExchangeVolume+"/files") && r.File == incusapi.BrokerCertPath
	})
	// The cert file is read once before the start only to remove a stale
	// one; the pin comes from the read after the start.
	lastCertAt := -1
	for i, r := range requests {
		if r.Method == http.MethodGet && strings.HasSuffix(r.Path, "/"+incusapi.BrokerExchangeVolume+"/files") && r.File == incusapi.BrokerCertPath {
			lastCertAt = i
		}
	}
	if importAt < 0 || createAt < importAt || initAt < createAt || pinsAt < initAt || startAt < pinsAt || certAt < 0 || lastCertAt < startAt {
		t.Fatalf("order import %d, create %d, init read %d, reconciler pin written %d, start %d, broker certificate read %d",
			importAt, createAt, initAt, pinsAt, startAt, lastCertAt)
	}

	instance, ok := c.fake.Instance("node-b", brokerOnB)
	if !ok || instance.StatusCode != api.Running || instance.Location != "node-b" || len(instance.Profiles) != 0 {
		t.Fatalf("broker on member B: %+v", instance.Instance)
	}
	config := instance.Config
	if config["oci.uid"] != "1000" || config["oci.gid"] != "1000" || config["security.idmap.isolated"] != "true" ||
		config[incusapi.BootstrapOwnerKey] != c.cfg.ControllerID.String() || config[incusapi.BootstrapIdentityKey] != testIdentity ||
		config[memberBrokerInitKey] != string(journal.Hash(memberBInit)) || config["volatile.base_image"] != releaseOnB {
		t.Fatalf("broker config: %v", config)
	}
	listen, ip, _ := originAddress(c.memberB().origin)
	// Incus refuses an instance without a root disk; no profile supplies one.
	if root := instance.Devices["root"]; root["type"] != "disk" || root["path"] != "/" || root["pool"] != "local" || len(instance.Profiles) != 0 {
		t.Fatalf("member broker root disk: %v, profiles %v", root, instance.Profiles)
	}
	if nic := instance.Devices["eth0"]; nic["network"] != "ops-mesh" || nic["ipv4.address"] != ip.String() {
		t.Fatalf("broker NIC: %v", nic)
	}
	if exchange := instance.Devices[incusapi.BrokerExchangeVolume]; exchange["readonly"] != "false" {
		t.Fatalf("the broker cannot publish its certificate: %v", exchange)
	}
	for volume, target := range map[string]string{memberBrokerStateVolume: memberBrokerStateTarget,
		"ops-sockets": memberBrokerSocketTarget, incusapi.BrokerExchangeVolume: incusapi.BrokerExchangeMount} {
		if device := instance.Devices[volume]; device["source"] != volume || device["path"] != target || device["pool"] != "local" {
			t.Fatalf("broker volume %s: %v", volume, device)
		}
		if _, onB := c.fake.Volume("node-b", "local", volume); !onB {
			t.Fatalf("volume %s is not on member B", volume)
		}
		if _, onA := c.fake.Volume("node-a", "local", volume); onA {
			t.Fatalf("volume %s was created on the original member", volume)
		}
	}
	for volume, dir := range map[string]string{memberBrokerStateVolume: "/private", memberBrokerStateVolume + " ": incusapi.BrokerControlKeyDir, incusapi.BrokerExchangeVolume: incusapi.BrokerCertDir} {
		if file, _ := c.fake.VolumeFile("node-b", "local", strings.TrimSpace(volume), dir); !file.Directory || file.Mode != 0700 || file.UID != testBrokerUID {
			t.Fatalf("broker directory %s on %s: %+v", dir, volume, file)
		}
	}
	if file, _ := c.fake.VolumeFile("node-b", "local", incusapi.BrokerExchangeVolume, incusapi.ReconcilerPinDir); !file.Directory || file.Mode != 0755 || file.UID != 0 {
		t.Fatalf("reconciler pin directory: %+v", file)
	}
	args, err := shellquote.Split(config["oci.entrypoint"])
	if err != nil {
		t.Fatal(err)
	}
	flag := func(name string) string {
		if i := slices.Index(args, name); i >= 0 && i+1 < len(args) {
			return args[i+1]
		}
		return ""
	}
	if flag("-control-listen") != listen || flag("-control-member") != c.members[1].ID.String() ||
		flag("-epoch") != c.memberB().epoch.String() || !slices.Contains(args, "-initialize-state") ||
		slices.Contains(args, "-control-dir") ||
		flag("-control-self-signed-key") != memberBrokerStateTarget+incusapi.BrokerControlKeyPath ||
		flag("-control-self-signed-cert") != incusapi.BrokerExchangeMount+incusapi.BrokerCertPath ||
		flag("-control-reconciler-pins") != incusapi.BrokerExchangeMount+incusapi.ReconcilerPinPath {
		t.Fatalf("broker arguments: %v", args)
	}
	for _, name := range []string{"-control-tls-cert", "-control-tls-key", "-control-client-ca", "-control-reconciler-pin"} {
		if slices.Contains(args, name) {
			t.Fatalf("broker is started with CA-based credentials: %v", args)
		}
	}
	// The reconciler's pin is on the exchange volume, root-owned and
	// read-only to the broker.
	reconcilerPin := c.reconcilerPin(t)
	pins, ok := c.fake.VolumeFile("node-b", "local", incusapi.BrokerExchangeVolume, incusapi.ReconcilerPinPath)
	if !ok || pins.UID != 0 || pins.GID != 0 || pins.Mode != incusapi.ReconcilerPinMode ||
		!bytes.Equal(pins.Data, brokercontrol.EncodePins([]brokercontrol.PeerPin{reconcilerPin})) {
		t.Fatalf("reconciler pin file: %+v", pins)
	}
	// The broker's pin is recorded for this incarnation and accepted.
	certificate, _ := c.fake.VolumeFile("node-b", "local", incusapi.BrokerExchangeVolume, incusapi.BrokerCertPath)
	recorded := c.brokerPin(t)
	if recorded.Incarnation.String() != config["volatile.uuid"] || recorded.Certificate != journal.Hash(derOf(t, certificate.Data)) {
		t.Fatalf("recorded broker pin %+v for incarnation %s", recorded, config["volatile.uuid"])
	}
	if status.Reason != memberBrokerReady {
		t.Fatalf("member B's broker did not answer over the pinned mTLS session: %+v", status)
	}
	wrapper, ok := c.fake.VolumeFile("node-b", "local", "ops-launch-wrapper", "/init-"+string(journal.Hash(memberBInit))+"/incus-ops-init")
	if !ok || string(wrapper.Data) != memberBInitHex || wrapper.UID != 0 || wrapper.Mode != 0755 {
		t.Fatalf("member B's init wrapper: %+v", wrapper)
	}
	if c.memberB().launcher() == nil {
		t.Fatal("member B has no launcher after its broker started")
	}
	// A later round rereads neither the init executable nor the staged
	// files of the same broker incarnation.
	c.fake.Requests()
	if status := c.sync(t); !status.Launched {
		t.Fatalf("second round: %+v", status)
	}
	for _, request := range c.fake.Requests() {
		if strings.HasSuffix(request.Path, "/files") || strings.HasSuffix(request.Path, "/sftp") {
			t.Fatalf("an idle round touched files: %+v", request)
		}
	}
}

func TestRestartedReconcilerRecoversMemberInitFromTheWrapperVolumeWithoutReadingTheStartedBroker(t *testing.T) {
	c := newBrokerCluster(t, nil, plainDoc("plain-a", "node-a"))
	if status := c.sync(t); !status.Launched {
		t.Fatalf("first launch: %+v", status)
	}
	c.fake.Requests()
	before := c.brokerPin(t)
	c.restartReconciler(t, c.storage)
	status, _ := c.controller.sync(t.Context(), c.memberB())
	if !status.Launched || status.Init != journal.Hash(memberBInit) || status.Reason != memberBrokerReady {
		t.Fatalf("restarted reconciler did not recover member B's broker: %+v", status)
	}
	for _, request := range c.fake.Requests() {
		if request.File == initartifact.Path || request.Method == http.MethodPost && request.Path == "/1.0/instances" ||
			request.Method == http.MethodPut && strings.HasSuffix(request.Path, "/state") ||
			request.File == incusapi.BrokerCertPath || strings.HasSuffix(request.Path, "/sftp") {
			t.Fatalf("restarted reconciler touched the running broker or reread its pin: %+v", request)
		}
	}
	if after := c.brokerPin(t); after != before {
		t.Fatalf("restart changed the pin: %+v, %+v", before, after)
	}
}

func TestBoundInstanceOnMemberBLaunchesOnlyAfterBsBrokerAcknowledgesAndHoldsItsMaterial(t *testing.T) {
	c := newBrokerCluster(t, []string{"app-b"}, boundDoc("app-b", "node-b"))
	c.queue.run(t)
	held := c.queue.status(t, nativeID(instanceKey("app-b")), func(s actionStatus) bool { return s.Reason == "member_broker_pending" })
	if held.Ready {
		t.Fatalf("bound instance ready without its broker: %+v", held)
	}
	staged, ok := c.fake.Instance("node-b", "app-b")
	if !ok || staged.StatusCode != api.Stopped || staged.Config["boot.autostart"] != "false" {
		t.Fatalf("bound instance was not staged held on member B: %+v", staged.Instance)
	}
	if c.broker.policies != 0 {
		t.Fatal("member B's broker received policy before it was launched")
	}

	status := c.sync(t)
	if !status.Ready || status.Reason != memberBrokerReady || status.MaterialReason != materialDelivered {
		t.Fatalf("member B's broker after one round: %+v", status)
	}
	prepared, err := c.queue.store.MemberPolicy(t.Context(), c.members[1].ID)
	if err != nil || prepared.Revision.Epoch != c.memberB().epoch {
		t.Fatalf("member B's policy: %+v, %v", prepared.Revision, err)
	}
	snapshot, _ := policy.DecodeBundle(prepared.Data)
	if len(snapshot.Bundle.Bindings) != 1 || snapshot.Bundle.Bindings[0].Instance != "app-b" || len(snapshot.Bundle.DNS)+len(snapshot.Bundle.Registries) != 0 {
		t.Fatalf("member B's policy grants %+v", snapshot.Bundle)
	}
	started := c.queue.status(t, nativeID(instanceKey("app-b")), ready)
	if !started.Ready {
		t.Fatalf("bound instance on member B: %+v", started)
	}
	instance, _ := c.fake.Instance("node-b", "app-b")
	if instance.StatusCode != api.Running {
		t.Fatalf("bound instance on member B was not started: %s", instance.Status)
	}
	entry, err := c.queue.store.Get(t.Context(), instanceKey("app-b"))
	if err != nil || entry.Launch == nil || entry.Launch.BindingID != snapshot.Bundle.Bindings[0].ID ||
		entry.Launch.Wrapper != journal.Hash(memberBInit) {
		t.Fatalf("launch record: %+v, %v", entry.Launch, err)
	}
	if _, onA := c.fake.Volume("node-a", "local", "ops-launch-contracts"); onA {
		t.Fatal("member B's launch contract was staged on the original member")
	}
}

func TestRemovedBoundInstanceIsRetainedOnItsMember(t *testing.T) {
	c := newBrokerCluster(t, []string{"app-b"}, plainDoc("keep", "node-a"), boundDoc("app-b", "node-b"))
	c.queue.run(t)
	key := instanceKey("app-b")
	id := nativeID(key)
	c.queue.status(t, id, func(s actionStatus) bool { return s.Reason == "member_broker_pending" })
	c.sync(t)
	c.queue.status(t, id, ready)
	before, err := c.queue.store.Get(t.Context(), key)
	if err != nil || before.Applied == nil || before.Launch == nil {
		t.Fatalf("bound instance before retirement: %+v, %v", before, err)
	}

	rev, err := c.queue.store.ActivateDesiredSnapshot(t.Context(), c.queue.active.Revision, strings.Repeat("b", 40), clusterSet(t, plainDoc("keep", "node-a")), nil)
	if err != nil {
		t.Fatal(err)
	}
	// Keep the runtime-only broker role installed by the fixture.
	graph := *c.queue.active.graph
	graph.nodes = maps.Clone(graph.nodes)
	delete(graph.nodes, id)
	c.queue.active.Revision, c.queue.active.graph = rev, &graph
	c.queue.publish(t)
	status := c.sync(t)
	if !status.Ready {
		t.Fatalf("member broker after revocation: %+v", status)
	}
	c.queue.status(t, id, func(s actionStatus) bool { return s.Revision == rev && s.Retained })
	after, err := c.queue.store.Get(t.Context(), key)
	if err != nil || after.Applied == nil || !after.Applied.Retained ||
		after.Applied.NativeUUID != before.Applied.NativeUUID || after.Applied.Member != c.members[1].ID.String() {
		t.Fatalf("retired instance journal: %+v, %v", after, err)
	}
	instance, exists := c.fake.Instance("node-b", "app-b")
	if !exists || instance.StatusCode != api.Stopped || instance.Devices["ops-launch"] != nil || instance.Devices["ops-socket"] != nil {
		t.Fatalf("retired native instance: %+v", instance.Instance)
	}
}

func TestMemberBrokerRestartForcesANewSessionAndMaterialBeforeItsBoundStarts(t *testing.T) {
	c := newBrokerCluster(t, []string{"app-b"}, boundDoc("app-b", "node-b"))
	c.queue.run(t)
	c.queue.status(t, nativeID(instanceKey("app-b")), func(s actionStatus) bool { return s.Reason == "member_broker_pending" })
	c.sync(t)
	c.queue.status(t, nativeID(instanceKey("app-b")), ready)
	ctx := t.Context()
	launch, err := c.queue.queue.launcherFor(c.members[1].ID.String())
	if err != nil || launch == nil {
		t.Fatalf("member B's launcher: %v", err)
	}
	n := c.queue.active.graph.nodes[nativeID(instanceKey("app-b"))]
	if _, _, err := c.queue.queue.readyGrant(ctx, launch, n, c.queue.active.Revision); err != nil {
		t.Fatalf("ready grant before the broker restart: %v", err)
	}

	before := c.broker.currentSession()
	c.broker.restart()
	if c.broker.currentSession() == before {
		t.Fatal("broker restart kept its session")
	}
	if _, _, err := c.queue.queue.readyGrant(ctx, launch, n, c.queue.active.Revision); err == nil {
		t.Fatal("a restarted broker's new session admitted a bound start without fresh policy and material")
	}
	status := c.sync(t)
	if !status.Ready || status.Session != c.broker.currentSession().String() {
		t.Fatalf("member B's broker after its restart: %+v", status)
	}
	if _, _, err := c.queue.queue.readyGrant(ctx, launch, n, c.queue.active.Revision); err != nil {
		t.Fatalf("fresh material for the new session did not admit the start: %v", err)
	}
}

func TestOriginalMemberProgressesWhileMemberBIsOffline(t *testing.T) {
	c := newBrokerCluster(t, []string{"app-b"}, plainDoc("plain-a", "node-a"), boundDoc("app-b", "node-b"))
	c.fake.SetOffline("node-b", true)
	// The startup verification of member B has expired: its record is
	// read again and reports it offline.
	c.brokers.members.now = func() time.Time { return time.Now().Add(time.Hour) }
	c.queue.run(t)
	status := c.sync(t)
	if status.Launched || status.Reason != "member_unavailable" {
		t.Fatalf("member B's broker while B is offline: %+v", status)
	}
	c.queue.status(t, nativeID(instanceKey("plain-a")), ready)
	held := c.queue.status(t, nativeID(instanceKey("app-b")), func(s actionStatus) bool { return s.Reason != "" })
	if held.Ready || held.Reason != "member_unavailable" {
		t.Fatalf("bound instance on the offline member: %+v", held)
	}
	if _, ok := c.fake.Instance("node-a", "plain-a"); !ok {
		t.Fatal("the original member's instance was not created")
	}
	for _, request := range c.fake.Requests() {
		if request.Server == "node-b" && !strings.HasPrefix(request.Path, "/1.0/cluster/") {
			t.Fatalf("offline member B was contacted: %+v", request)
		}
	}
}

func TestOriginalMemberKeepsItsOwnBrokerAndGetsNoMemberBroker(t *testing.T) {
	c := newBrokerCluster(t, []string{"app-a"}, boundDoc("app-a", "node-a"))
	if c.brokers.broker(c.members[0].ID.String()) != nil {
		t.Fatal("a member broker was configured for the original member")
	}
	c.queue.run(t)
	c.sync(t)
	if _, ok := c.fake.Instance("node-a", memberBrokerPrefix+"node-a"); ok {
		t.Fatal("a member broker was created on the original member")
	}
	// Without the original broker's launcher the original member waits for
	// its binding, as before; member B's broker never stands in for it.
	staged := c.queue.status(t, nativeID(instanceKey("app-a")), func(s actionStatus) bool { return s.Reason != "" })
	if staged.Reason != "secret_binding_pending" {
		t.Fatalf("bound instance on the original member: %+v", staged)
	}
	snapshot, _ := policy.DecodeBundle(func() []byte {
		p, _ := c.queue.store.MemberPolicy(t.Context(), c.members[1].ID)
		return p.Data
	}())
	for _, binding := range snapshot.Bundle.Bindings {
		if binding.Instance == "app-a" {
			t.Fatal("member B's broker was granted the original member's workload")
		}
	}
}

func TestMemberBrokerRestartAndRebuildWithKeptStateKeepTheirPin(t *testing.T) {
	c := newBrokerCluster(t, nil, plainDoc("plain-a", "node-a"))
	if status := c.sync(t); status.Reason != memberBrokerReady {
		t.Fatalf("first launch: %+v", status)
	}
	pinned := c.brokerPin(t)
	// A crash, host restart or rebuild keeps the instance and its volumes:
	// the broker derives the same certificate from its kept key.
	c.fake.SetInstanceState("node-b", brokerOnB, api.Stopped)
	c.fake.Requests()
	status := c.sync(t)
	if status.Reason != memberBrokerReady || c.host.startCount() != 2 {
		t.Fatalf("restarted broker: %+v after %d starts", status, c.host.startCount())
	}
	if c.brokerPin(t) != pinned {
		t.Fatalf("the pin changed across a restart with kept state: %+v, %+v", pinned, c.brokerPin(t))
	}
	for _, request := range c.fake.Requests() {
		if request.File == incusapi.BrokerCertPath {
			t.Fatalf("the reconciler reread the certificate of a pinned incarnation: %+v", request)
		}
	}
}

func TestRecreatedMemberBrokerIsPinnedAgainFromWhatItPublishes(t *testing.T) {
	c := newBrokerCluster(t, nil, plainDoc("plain-a", "node-a"))
	if status := c.sync(t); status.Reason != memberBrokerReady {
		t.Fatalf("first launch: %+v", status)
	}
	first := c.brokerPin(t)

	// Recreated with kept volumes: a new incarnation whose certificate is
	// read again, and its kept key gives the same pin.
	c.fake.DeleteInstance("node-b", brokerOnB)
	c.fake.Requests()
	if status := c.sync(t); status.Reason != memberBrokerReady {
		t.Fatalf("recreated broker with kept state: %+v", status)
	}
	instance, _ := c.fake.Instance("node-b", brokerOnB)
	second := c.brokerPin(t)
	if second.Incarnation == first.Incarnation || second.Incarnation.String() != instance.Config["volatile.uuid"] || second.Certificate != first.Certificate {
		t.Fatalf("recreated broker with kept state pinned %+v after %+v", second, first)
	}
	if requestIndex(c.fake.Requests(), func(r clusterfake.Request) bool {
		return r.File == incusapi.BrokerCertPath && r.Method == http.MethodGet
	}) < 0 {
		t.Fatal("the certificate of a new incarnation was not read")
	}

	// Fully recreated, its state lost: a new key, a new pin. Until it
	// published, no broker of that member is accepted.
	c.fake.DeleteInstance("node-b", brokerOnB)
	c.fake.RemoveVolumeFile("node-b", "local", memberBrokerStateVolume, incusapi.BrokerControlKeyPath)
	if status := c.sync(t); status.Reason != memberBrokerReady {
		t.Fatalf("fully recreated broker: %+v", status)
	}
	third := c.brokerPin(t)
	if third.Incarnation == second.Incarnation || third.Certificate == second.Certificate {
		t.Fatalf("fully recreated broker kept the old pin: %+v, %+v", second, third)
	}
	certificate, _ := c.fake.VolumeFile("node-b", "local", incusapi.BrokerExchangeVolume, incusapi.BrokerCertPath)
	if third.Certificate != journal.Hash(derOf(t, certificate.Data)) {
		t.Fatalf("the pin %+v is not the certificate the new broker published", third)
	}
}

func TestMemberBrokerOfAnEarlierReleaseIsRecreatedFromThePinnedRelease(t *testing.T) {
	c := newBrokerCluster(t, nil, plainDoc("plain-a", "node-a"))
	if status := c.sync(t); status.Reason != memberBrokerReady {
		t.Fatalf("first launch: %+v", status)
	}
	first := c.brokerPin(t)
	// The broker still runs the release of an earlier management upgrade.
	c.fake.SetInstanceConfig("node-b", brokerOnB, "volatile.base_image", strings.Repeat("e", 64))
	status := c.sync(t)
	if status.Reason != memberBrokerReady || status.ReleaseHeld || status.Release != releaseOnB {
		t.Fatalf("rolled broker: %+v", status)
	}
	instance, ok := c.fake.Instance("node-b", brokerOnB)
	if !ok || instance.StatusCode != api.Running || instance.Config["volatile.base_image"] != releaseOnB ||
		instance.Config[memberBrokerInitKey] != string(journal.Hash(memberBInit)) {
		t.Fatalf("broker after the roll: %+v", instance.Instance)
	}
	second := c.brokerPin(t)
	if second.Incarnation == first.Incarnation || second.Incarnation.String() != instance.Config["volatile.uuid"] || second.Certificate != first.Certificate {
		t.Fatalf("rolled broker with kept state pinned %+v after %+v", second, first)
	}
}

func TestStaleCertificateOfAnEarlierIncarnationIsNeverPinned(t *testing.T) {
	c := newBrokerCluster(t, nil, plainDoc("plain-a", "node-a"))
	if status := c.sync(t); status.Reason != memberBrokerReady {
		t.Fatalf("first launch: %+v", status)
	}
	stale, _ := c.fake.VolumeFile("node-b", "local", incusapi.BrokerExchangeVolume, incusapi.BrokerCertPath)
	// The new incarnation never publishes: the old certificate on the kept
	// exchange volume must not stand in for it.
	c.fake.OnStart(nil)
	c.fake.DeleteInstance("node-b", brokerOnB)
	c.brokers.certWait = time.Second
	status, _ := c.controller.sync(t.Context(), c.memberB())
	if status.Reason != memberBrokerPinPending || status.Launched {
		t.Fatalf("a broker that published nothing: %+v", status)
	}
	if _, ok := c.fake.VolumeFile("node-b", "local", incusapi.BrokerExchangeVolume, incusapi.BrokerCertPath); ok {
		t.Fatal("the stale certificate was kept for the new incarnation")
	}
	if pin := c.brokerPin(t); pin.Certificate == journal.Hash(derOf(t, stale.Data)) && pin.Incarnation.String() == c.instanceUUID(t) {
		t.Fatalf("the stale certificate was pinned for the new incarnation: %+v", pin)
	}
	if _, err := c.memberB().rpc.GetStatus(t.Context()); err == nil {
		t.Fatal("the old broker pin still admits a broker of the new incarnation")
	}
}

func (c *brokerCluster) instanceUUID(t *testing.T) string {
	t.Helper()
	instance, ok := c.fake.Instance("node-b", brokerOnB)
	if !ok {
		t.Fatal("no broker on member B")
	}
	return instance.Config["volatile.uuid"]
}

func TestNewReconcilerKeyReachesTheBrokerBeforeTheNextConnection(t *testing.T) {
	c := newBrokerCluster(t, nil, plainDoc("plain-a", "node-a"))
	if status := c.sync(t); status.Reason != memberBrokerReady {
		t.Fatalf("first launch: %+v", status)
	}
	old := c.brokers
	pinned := c.brokerPin(t)
	// The reconciler lost its storage and created a new key.
	c.restartReconciler(t, t.TempDir())
	status := c.sync(t)
	if status.Reason != memberBrokerReady {
		t.Fatalf("broker with the new reconciler key: %+v", status)
	}
	pins, _ := c.fake.VolumeFile("node-b", "local", incusapi.BrokerExchangeVolume, incusapi.ReconcilerPinPath)
	if !bytes.Equal(pins.Data, brokercontrol.EncodePins([]brokercontrol.PeerPin{c.reconcilerPin(t)})) {
		t.Fatalf("the broker's pin file does not name the new reconciler: %q", pins.Data)
	}
	if c.brokerPin(t) != pinned || c.host.startCount() != 1 {
		t.Fatalf("a new reconciler key re-pinned or restarted the broker: %+v, %d starts", c.brokerPin(t), c.host.startCount())
	}
	// The old reconciler key is no longer accepted by the broker.
	if _, err := old.byID[c.members[1].ID.String()].rpc.GetStatus(t.Context()); err == nil {
		t.Fatal("the broker still accepts the replaced reconciler key")
	}
}

func TestUnenrolledMemberLosesItsBrokerPinAtOnce(t *testing.T) {
	c := newBrokerCluster(t, nil, plainDoc("plain-a", "node-a"))
	if status := c.sync(t); status.Reason != memberBrokerReady {
		t.Fatalf("first launch: %+v", status)
	}
	if err := c.brokers.unenroll(t.Context(), c.members[1].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := c.memberB().rpc.GetStatus(t.Context()); err == nil {
		t.Fatal("an unenrolled member's broker is still accepted")
	}
	if pin := c.brokerPin(t); pin != (journal.BrokerPin{}) {
		t.Fatalf("the journal kept the pin of an unenrolled member: %+v", pin)
	}

	// A reconciler started without member B in its enrollment forgets B's
	// pin before it connects anywhere.
	if status := c.sync(t); status.Reason != memberBrokerReady {
		t.Fatalf("re-pinned: %+v", status)
	}
	if c.brokerPin(t) == (journal.BrokerPin{}) {
		t.Fatal("member B was not pinned again")
	}
	cluster := *c.cfg.Cluster
	cluster.Members = cluster.Members[:1]
	identity, err := ReconcilerControlIdentity(c.storage, c.cfg.ControllerID)
	if err != nil {
		t.Fatal(err)
	}
	brokers, err := newMemberBrokers(t.Context(), c.brokers.cfg, identity, &cluster, c.brokers.members, c.brokers.store, newBindingRetention(c.authority))
	if err != nil || brokers != nil {
		t.Fatalf("member brokers without member B: %+v, %v", brokers, err)
	}
	if pin := c.brokerPin(t); pin != (journal.BrokerPin{}) {
		t.Fatalf("a reconciler without member B kept its pin: %+v", pin)
	}
}

func TestBrokerPrivateKeyNeverLeavesTheBrokerStateVolume(t *testing.T) {
	c := newBrokerCluster(t, []string{"app-b"}, boundDoc("app-b", "node-b"))
	c.queue.run(t)
	if status := c.sync(t); !status.Ready {
		t.Fatalf("member B's broker: %+v", status)
	}
	c.queue.status(t, nativeID(instanceKey("app-b")), ready)
	keyFile, ok := c.fake.VolumeFile("node-b", "local", memberBrokerStateVolume, incusapi.BrokerControlKeyPath)
	if !ok || keyFile.Mode != 0o600 || keyFile.UID != testBrokerUID {
		t.Fatalf("broker key: %+v", keyFile)
	}
	secret := keyFile.Data
	// The reconciler never asks for the key file.
	for _, request := range c.fake.Requests() {
		if request.File == incusapi.BrokerControlKeyPath {
			t.Fatalf("the reconciler read the broker's key: %+v", request)
		}
	}
	for _, member := range []string{"node-a", "node-b"} {
		for _, volume := range c.fake.VolumeNames(member) {
			pool, name, _ := strings.Cut(volume, "/")
			for path, file := range c.fake.VolumeFiles(member, pool, name) {
				if member == "node-b" && name == memberBrokerStateVolume && path == incusapi.BrokerControlKeyPath {
					continue
				}
				if bytes.Contains(file.Data, secret) {
					t.Fatalf("the broker key appears in %s:%s%s", member, volume, path)
				}
			}
		}
	}
	// Neither the journal nor the reconciler's own storage hold it.
	for _, dir := range []string{c.journal, c.storage} {
		if err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if bytes.Contains(data, secret) {
				t.Fatalf("the broker key appears in %s", path)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	// The reconciler's own key stays in its storage, mode 0600.
	info, err := os.Stat(filepath.Join(c.storage, brokercontrol.ReconcilerKeyDirectory, "reconciler.key"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("reconciler key: %v, %v", info, err)
	}
}

func TestMemberBrokerCauseIsLoggedOncePerChange(t *testing.T) {
	core, logs := zapobserver.New(zap.InfoLevel)
	logger := zap.New(core)
	var c memberBrokerController
	status := memberBrokerStatus{Member: "node-b", Reason: memberBrokerUnavailable}
	cause := errors.New("native operation Failure: instance create refused")

	c.logCause(logger, status, cause)
	c.logCause(logger, status, cause)
	c.logCause(logger, status, errors.New("another cause"))
	c.logCause(logger, memberBrokerStatus{Member: "node-b", Reason: memberBrokerReady}, nil)
	c.logCause(logger, memberBrokerStatus{Member: "node-b", Reason: memberBrokerReady}, nil)

	entries := logs.All()
	if len(entries) != 3 || entries[0].Level != zap.WarnLevel || entries[2].Message != "member broker recovered" {
		t.Fatalf("logged %d entries: %+v", len(entries), entries)
	}
	if got := fmt.Sprint(entries[0].ContextMap()["error"]); !strings.Contains(got, "instance create refused") {
		t.Fatalf("cause: %s", got)
	}
}

type stalledMemberWriter struct {
	memberWriters
	stalled chan struct{}
	once    sync.Once
}

func (w *stalledMemberWriter) ForMember(ctx context.Context, name string) (*incusapi.Writer, error) {
	if name == "node-stalled" {
		w.once.Do(func() { close(w.stalled) })
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return w.memberWriters.ForMember(ctx, name)
}

func TestMemberBrokerControllerPublishesWhileAnotherMemberIsStalled(t *testing.T) {
	cluster := newBrokerCluster(t, nil, plainDoc("plain-a", "node-a"))
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	blockedID := uuid.New()
	blocked := &memberBroker{member: manifest.MemberEnrollment{Name: "node-stalled", ID: blockedID}}
	dispatch := cluster.brokers.members
	writer := &stalledMemberWriter{memberWriters: dispatch.cluster, stalled: make(chan struct{})}
	dispatch.cluster = writer
	dispatch.members[blockedID.String()] = blocked.member

	st := cluster.queue.st
	if err := st.Create(ctx, typed.NewResource[sourceSpec, sourceExtension](metadata(sourceType, sourceID), cluster.queue.active)); err != nil {
		t.Fatal(err)
	}
	loop, err := cosi.NewRuntime(st, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	for _, broker := range []*memberBroker{blocked, cluster.memberB()} {
		if err := loop.RegisterController(&memberBrokerController{brokers: cluster.brokers, broker: broker, st: st}); err != nil {
			t.Fatal(err)
		}
	}
	done := make(chan error, 1)
	go func() { done <- loop.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("runtime: %v", err)
		}
	}()
	select {
	case <-writer.stalled:
	case <-ctx.Done():
		t.Fatal("stalled member did not enter its writer")
	}

	id := metadata(memberBrokerType, cluster.memberB().member.ID.String())
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		item, err := st.Get(ctx, id)
		if err == nil && item.(*memberBrokerResource).TypedSpec().Ready {
			break
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatalf("healthy member did not publish readiness during the stall: %v", item)
		}
	}
	if _, err := st.Get(ctx, metadata(memberBrokerType, blockedID.String())); !state.IsNotFoundError(err) {
		t.Fatalf("stalled member unexpectedly completed a round: %v", err)
	}
}

// A member over a WAN link answers each read in seconds. In steady state a
// round only exchanges policy; the broker instance and its volumes are
// verified again only after verifyEvery or when the exchange fails.
func TestSteadyMemberBrokerRoundsDoNotReverifyTheMember(t *testing.T) {
	c := newBrokerCluster(t, []string{"app-b"}, boundDoc("app-b", "node-b"))
	c.controller.verifyEvery = time.Hour
	c.queue.run(t)
	if status := c.sync(t); !status.Ready {
		t.Fatalf("first round: %+v", status)
	}
	c.fake.Requests() // Requests returns what came since the last call.
	if status := c.sync(t); !status.Ready {
		t.Fatalf("steady round: %+v", status)
	}
	for _, request := range c.fake.Requests() {
		if request.Server == "node-b" && (strings.Contains(request.Path, "/storage-pools/") ||
			strings.HasSuffix(request.Path, "/instances/"+c.memberB().instanceName())) {
			t.Fatalf("steady round re-verified the member broker: %+v", request)
		}
	}

	// A failed exchange verifies the member again on the next round.
	c.broker.restart()
	c.controller.verified = time.Time{}
	c.fake.Requests()
	if status := c.sync(t); !status.Ready {
		t.Fatalf("round after the cache was dropped: %+v", status)
	}
	reverified := false
	for _, request := range c.fake.Requests() {
		reverified = reverified || (request.Server == "node-b" && strings.HasSuffix(request.Path, "/instances/"+c.memberB().instanceName()))
	}
	if !reverified {
		t.Fatal("a dropped cache did not verify the member broker again")
	}
}
