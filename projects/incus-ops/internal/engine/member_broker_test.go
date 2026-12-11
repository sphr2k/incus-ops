package engine

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"fmt"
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
	"github.com/sphr2k/incus-ops/internal/issuer"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/material"
	"github.com/sphr2k/incus-ops/internal/observer"
	"github.com/sphr2k/incus-ops/internal/policy"
	"github.com/sphr2k/incus-ops/internal/reconcile"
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
		policy.Ack{Version: policy.Version, Revision: b.revision, Ready: slices.Clone(b.bindings), RefreshedAt: now},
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
	issuer     *issuer.Issuer
	authority  *material.Authority
	retention  *bindingRetention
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
	if err := cluster.ValidateIssued(controller); err != nil {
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
	store, err := journal.InitializeCluster(ctx, filepath.Join(t.TempDir(), "journal"), journal.Binding{Controller: controller, Server: uuid.New(), Source: uuid.New()}, members)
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

	iss, err := issuer.Open(brokercontrol.ControlIssuerConfig(t.TempDir(), controller))
	if err != nil {
		t.Fatal(err)
	}
	authority, err := material.NewAuthority(material.Config{CredentialsDir: selectorCredentials(t)})
	if err != nil {
		t.Fatal(err)
	}
	retention := newBindingRetention(authority)
	options := reconcile.Options{AllowPower: true}
	brokers, err := newMemberBrokers(ctx, memberBrokerConfig{deployment: controller, identity: testIdentity,
		launch:      reconcile.LaunchConfig{Pool: "local", Wrapper: "ops-launch-wrapper", Contracts: "ops-launch-contracts", Sockets: "ops-sockets"},
		localMember: "node-a", options: options}, iss, cluster, dispatch, store, retention)
	if err != nil || brokers == nil {
		t.Fatalf("member brokers: %v", err)
	}
	t.Cleanup(brokers.Close)

	// Member B's broker serves the identity the reconciler issued for it.
	creds, err := brokercontrol.IssueMemberCredentials(ctx, iss, controller, members[1].ID, cluster.Members[1].Broker.Epoch, origin)
	if err != nil {
		t.Fatal(err)
	}
	pair, err := tls.X509KeyPair(creds.BrokerChainPEM, creds.BrokerKeyPEM)
	if err != nil {
		t.Fatal(err)
	}
	trust, err := brokercontrol.NewPeerTrust(brokercontrol.BrokerIdentity(controller, members[1].ID), brokercontrol.ReconcilerIdentity(controller),
		pair, creds.Roots, creds.ReconcilerPins)
	if err != nil {
		t.Fatal(err)
	}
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
	return &brokerCluster{fake: fake, members: members, cfg: cfg, broker: broker, brokers: brokers, issuer: iss,
		authority: authority, retention: retention,
		queue:      &clusterQueue{queue: q, st: st, store: store, runtime: r, active: active},
		controller: &memberBrokerController{brokers: brokers, st: st}}
}

// selectorCredentials is the reconciler's credential directory with one
// workload secret.
func selectorCredentials(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	secret := filepath.Join(dir, "ops-workload", "app")
	if err := os.MkdirAll(secret, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(secret, "TOKEN"), []byte("synthetic-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// testSecretBinding returns the binding a configuration with one secret
// environment variable compiles to.
func testSecretBinding(t *testing.T) func(manifest.Identity) *manifest.InstanceBinding {
	t.Helper()
	projection := policy.Projection{Source: policy.ProviderSource{LocalFile: &policy.LocalSource{Volume: "ops-workload", Directory: "app"}}, Key: "TOKEN"}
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
	status := c.controller.sync(ctx, c.memberB())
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

func requestIndex(requests []clusterfake.Request, match func(clusterfake.Request) bool) int {
	return slices.IndexFunc(requests, match)
}

func TestMemberBrokerIsCreatedOnItsMemberWithVolumesAndTLSAndReadsInitBeforeItsFirstStart(t *testing.T) {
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
	tlsAt := requestIndex(requests, func(r clusterfake.Request) bool {
		return strings.HasSuffix(r.Path, "/"+memberBrokerTLSVolume+"/files") && strings.HasPrefix(r.File, "/tls-")
	})
	startAt := requestIndex(requests, func(r clusterfake.Request) bool {
		return r.Method == http.MethodPut && r.Path == "/1.0/instances/"+brokerOnB+"/state"
	})
	if importAt < 0 || createAt < importAt || initAt < createAt || tlsAt < initAt || startAt < tlsAt {
		t.Fatalf("order import %d, create %d, init read %d, TLS staged %d, start %d", importAt, createAt, initAt, tlsAt, startAt)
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
	if nic := instance.Devices["eth0"]; nic["network"] != "ops-mesh" || nic["ipv4.address"] != ip.String() {
		t.Fatalf("broker NIC: %v", nic)
	}
	for volume, target := range map[string]string{memberBrokerControlVolume: memberBrokerControlTarget, memberBrokerStateVolume: memberBrokerStateTarget,
		"ops-sockets": memberBrokerSocketTarget, memberBrokerTLSVolume: memberBrokerTLSTarget} {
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
	if private, _ := c.fake.VolumeFile("node-b", "local", memberBrokerStateVolume, "/private"); !private.Directory || private.Mode != 0700 || private.UID != testBrokerUID {
		t.Fatalf("broker state /private: %+v", private)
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
		flag("-control-dir") != memberBrokerControlTarget || flag("-control-reconciler-pin") == "" {
		t.Fatalf("broker arguments: %v", args)
	}
	for _, name := range []string{"-control-tls-cert", "-control-tls-key", "-control-client-ca"} {
		file, ok := c.fake.VolumeFile("node-b", "local", memberBrokerTLSVolume, strings.TrimPrefix(flag(name), memberBrokerTLSTarget))
		if !ok || file.Mode != 0400 || file.UID != testBrokerUID || len(file.Data) == 0 {
			t.Fatalf("%s staged as %+v", name, file)
		}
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
	restarted, err := newMemberBrokers(t.Context(), c.brokers.cfg, c.issuer, c.cfg.Cluster, c.brokers.members, c.brokers.store, newBindingRetention(c.authority))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restarted.Close)
	c.controller.brokers = restarted
	c.brokers = restarted
	status := c.controller.sync(t.Context(), c.memberB())
	if !status.Launched || status.Init != journal.Hash(memberBInit) {
		t.Fatalf("restarted reconciler did not recover member B's broker: %+v", status)
	}
	for _, request := range c.fake.Requests() {
		if request.File == initartifact.Path || request.Method == http.MethodPost && request.Path == "/1.0/instances" ||
			request.Method == http.MethodPut && strings.HasSuffix(request.Path, "/state") {
			t.Fatalf("restarted reconciler touched the running broker: %+v", request)
		}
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
