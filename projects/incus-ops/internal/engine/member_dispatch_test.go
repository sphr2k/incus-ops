package engine

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	cosi "github.com/cosi-project/runtime/pkg/controller/runtime"
	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/resource/typed"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"
	"go.uber.org/zap"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/observer"
	"github.com/sphr2k/incus-ops/internal/policy"
	"github.com/sphr2k/incus-ops/internal/reconcile"
)

type memberRequest struct {
	server, method, path, target string
}

// fakeMembers is an Incus cluster of node-a (the pinned endpoint) and node-b,
// each answering at its own address with the same pinned certificate. The
// cluster database (member records, instances, volumes, operations) is
// shared, as in Incus; every request is logged with the server that served
// it and its target.
type fakeMembers struct {
	t         *testing.T
	mu        sync.Mutex
	clustered bool
	records   map[string]map[string]any
	instances map[string]*api.Instance
	// volumes are keyed by member and name: local volume names repeat.
	volumes  map[string]*api.StorageVolume
	requests []memberRequest
	config   incusapi.Config
}

func newFakeMembers(t *testing.T, clustered bool) *fakeMembers {
	t.Helper()
	f := &fakeMembers{t: t, clustered: clustered, records: make(map[string]map[string]any),
		instances: make(map[string]*api.Instance), volumes: make(map[string]*api.StorageVolume)}
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	der, err := x509.CreateCertificate(rand.Reader, template, template, public, private)
	if err != nil {
		t.Fatal(err)
	}
	key, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	clientCert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	clientCAs := x509.NewCertPool()
	clientCAs.AppendCertsFromPEM(clientCert)
	var shared []tls.Certificate
	var pin []byte
	for i, member := range memberFixture() {
		server := httptest.NewUnstartedServer(f.serve(member.Name))
		server.TLS = &tls.Config{ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: clientCAs, Certificates: shared}
		server.StartTLS()
		t.Cleanup(server.Close)
		shared, pin = server.TLS.Certificates, server.Certificate().Raw
		if i == 0 {
			f.config.Endpoint = server.URL
		}
		f.records[member.Name] = map[string]any{"server_name": member.Name, "url": server.URL, "status": "Online",
			"config": map[string]string{"user.incus-ops.enrollment": member.ID.String()}}
	}
	f.config.Project = "lab"
	f.config.ServerCertPEM = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: pin}))
	f.config.ClientCertPEM, f.config.ClientKeyPEM = string(clientCert), string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}))
	return f
}

func (f *fakeMembers) set(member, field string, value any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.records[member][field] = value
}

// served returns the logged requests that match keep.
func (f *fakeMembers) served(keep func(memberRequest) bool) []memberRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []memberRequest
	for _, request := range f.requests {
		if keep(request) {
			out = append(out, request)
		}
	}
	return out
}

func (f *fakeMembers) reply(w http.ResponseWriter, metadata any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("ETag", `"rev-1"`)
	_ = json.NewEncoder(w).Encode(map[string]any{"type": "sync", "status_code": 200, "metadata": metadata})
}

func (f *fakeMembers) accept(w http.ResponseWriter) {
	id := uuid.NewString()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(map[string]any{"type": "async", "status_code": 100, "operation": "/1.0/operations/" + id,
		"metadata": api.Operation{ID: id, StatusCode: api.Running, Status: "Running"}})
}

func (f *fakeMembers) fail(w http.ResponseWriter, status int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"type": "error", "error_code": status, "error": http.StatusText(status)})
}

func (f *fakeMembers) serve(server string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		target := r.URL.Query().Get("target")
		f.mu.Lock()
		defer f.mu.Unlock()
		f.requests = append(f.requests, memberRequest{server, r.Method, r.URL.Path, target})
		path := r.URL.Path
		switch {
		case path == "/1.0":
			f.reply(w, map[string]any{"auth": "trusted", "api_extensions": []string{"storage", "projects", "clustering", "instances", "network"},
				"environment": map[string]any{"server_clustered": f.clustered, "server_name": server, "architectures": []string{"x86_64"}}})
		case strings.HasPrefix(path, "/1.0/cluster/members/"):
			record, known := f.records[strings.TrimPrefix(path, "/1.0/cluster/members/")]
			if !known {
				f.fail(w, http.StatusNotFound)
				return
			}
			f.reply(w, maps.Clone(record))
		case path == "/1.0/projects/lab":
			f.reply(w, map[string]any{"name": "lab", "config": map[string]string{"features.storage.volumes": "true"}})
		case path == "/1.0/storage-pools/local":
			f.reply(w, map[string]any{"name": "local", "driver": "dir", "status": "Created", "locations": []string{"node-a", "node-b"}})
		case path == "/1.0/storage-pools/local/volumes/custom" && r.Method == http.MethodGet:
			volumes := make([]*api.StorageVolume, 0, len(f.volumes))
			for _, volume := range f.volumes {
				volumes = append(volumes, volume)
			}
			f.reply(w, volumes)
		case path == "/1.0/storage-pools/local/volumes/custom" && r.Method == http.MethodPost:
			var payload api.StorageVolumesPost
			_ = json.NewDecoder(r.Body).Decode(&payload)
			f.volumes[target+"/"+payload.Name] = &api.StorageVolume{StorageVolumePut: payload.StorageVolumePut, Name: payload.Name,
				Type: "custom", ContentType: payload.ContentType, Project: "lab", Location: target}
			f.reply(w, nil)
		case strings.HasPrefix(path, "/1.0/storage-pools/local/volumes/custom/"):
			volume, known := f.volumes[target+"/"+strings.TrimPrefix(path, "/1.0/storage-pools/local/volumes/custom/")]
			if !known {
				f.fail(w, http.StatusNotFound)
				return
			}
			f.reply(w, volume)
		case path == "/1.0/instances" && r.Method == http.MethodGet:
			instances := make([]*api.Instance, 0, len(f.instances))
			for _, instance := range f.instances {
				instances = append(instances, instance)
			}
			f.reply(w, instances)
		case path == "/1.0/instances" && r.Method == http.MethodPost:
			var payload api.InstancesPost
			_ = json.NewDecoder(r.Body).Decode(&payload)
			config := maps.Clone(payload.Config)
			config["volatile.uuid"] = uuid.NewString()
			if payload.Source.Protocol == "oci" {
				config["image.type"] = "oci"
			}
			put := payload.InstancePut
			put.Config = config
			location := target
			if !f.clustered {
				location = "none"
			}
			f.instances[payload.Name] = &api.Instance{InstancePut: put, Name: payload.Name, Project: "lab", Type: string(payload.Type),
				StatusCode: api.Stopped, Status: "Stopped", Location: location, ExpandedConfig: maps.Clone(config)}
			f.accept(w)
		case strings.HasPrefix(path, "/1.0/instances/") && r.Method == http.MethodGet:
			instance, known := f.instances[strings.TrimPrefix(path, "/1.0/instances/")]
			if !known {
				f.fail(w, http.StatusNotFound)
				return
			}
			f.reply(w, instance)
		case strings.HasPrefix(path, "/1.0/operations/"):
			f.reply(w, api.Operation{ID: strings.TrimPrefix(path, "/1.0/operations/"), StatusCode: api.Success, Status: "Success"})
		default:
			f.fail(w, http.StatusNotFound)
		}
	}
}

// clusterQueue is a cluster-mode runtime's queue as setup builds it: the
// cluster connection with its startup checks, the member dispatch, a cluster
// journal holding the accepted snapshot and the registered COSI controller.
type clusterQueue struct {
	queue   *workQueue
	st      state.State
	store   *journal.Journal
	runtime *Runtime
	active  sourceSpec
}

func newClusterQueue(t *testing.T, f *fakeMembers, bound []string, docs ...string) *clusterQueue {
	t.Helper()
	ctx := t.Context()
	members := memberFixture()
	cfg := Config{ControllerID: uuid.New(), Apply: true, Incus: f.config, Observer: observer.Options{Pools: []string{"local"}},
		Cluster: &ClusterConfig{StandaloneMember: "node-a"}}
	for _, member := range members {
		cfg.Cluster.Members = append(cfg.Cluster.Members, ClusterMember{Name: member.Name, Enrollment: member.ID, Pools: []string{"local"}})
	}
	r := &Runtime{}
	t.Cleanup(func() { _ = r.Close() })
	w, dispatch, _, err := r.connect(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	store, err := journal.InitializeCluster(ctx, filepath.Join(t.TempDir(), "journal"), journal.Binding{Controller: cfg.ControllerID, Server: uuid.New(), Source: uuid.New()}, members)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	var bindings []manifest.Identity
	for _, name := range bound {
		bindings = append(bindings, instanceKey(name))
	}
	if _, err := store.ActivateDesiredSnapshot(ctx, journal.Revision{}, strings.Repeat("a", 40), clusterSet(t, docs...), bindings); err != nil {
		t.Fatal(err)
	}
	source := &sourceController{store: store, project: "lab", pools: []string{"local"}, members: members}
	active, err := source.restore(ctx)
	if err != nil || active.graph == nil {
		t.Fatalf("restore: %v", err)
	}
	active.Fresh = true
	for _, name := range bound {
		// A configuration with secret references compiles to exactly this.
		n := active.graph.nodes[nativeID(instanceKey(name))]
		n.binding, n.bound = &manifest.InstanceBinding{Provider: policy.Doppler}, true
		active.graph.nodes[nativeID(instanceKey(name))] = n
	}
	st := state.WrapCore(inmem.NewState())
	scopes := []observer.Scope{{Project: "lab", Kind: observer.ProfileType}}
	for _, member := range members {
		scopes = append(scopes, observer.Scope{Project: "lab", Kind: observer.InstanceType, Member: member.ID.String()},
			observer.Scope{Project: "lab", Kind: observer.VolumeType, Pool: "local", Member: member.ID.String()})
	}
	for _, scope := range scopes {
		coverage := observer.CoverageSpec{Scope: scope, Connected: true, Complete: true, LastSuccess: time.Now()}
		if err := st.Create(ctx, observer.NewCoverage(coverage)); err != nil {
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
	q := newWorkQueue(cfg, st, store, w, dispatch)
	if err := q.buildAppliers(cfg, reconcile.Options{AllowPower: true}); err != nil {
		t.Fatal(err)
	}
	if len(bound) != 0 {
		stager, err := q.newApplier(q.stageGuard, reconcile.Options{AllowPower: true})
		if err != nil {
			t.Fatal(err)
		}
		q.stager = stager
	}
	return &clusterQueue{queue: q, st: st, store: store, runtime: r, active: active}
}

// run registers the queue in a COSI runtime and publishes the source.
func (c *clusterQueue) run(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	watching := make(chan struct{})
	st := sourceWatchState{State: c.st, watching: watching}
	loop, err := cosi.NewRuntime(st, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	if err := loop.RegisterQController(c.queue); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- loop.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
			t.Errorf("runtime: %v", err)
		}
	})
	select {
	case <-watching:
	case <-time.After(5 * time.Second):
		t.Fatal("queue did not subscribe to the source")
	}
	if err := c.st.Create(ctx, typed.NewResource[sourceSpec, sourceExtension](metadata(sourceType, sourceID), c.active)); err != nil {
		t.Fatal(err)
	}
}

// status waits until the action status of id satisfies done.
func (c *clusterQueue) status(t *testing.T, id resource.ID, done func(actionStatus) bool) actionStatus {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	var last actionStatus
	for time.Now().Before(deadline) {
		if item, err := c.st.Get(t.Context(), metadata(statusType, id)); err == nil {
			last = *item.(*statusResource).TypedSpec()
			if done(last) {
				return last
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("%s did not reach the expected status, last %+v", id, last)
	return last
}

func ociInstanceDoc(name, member string) string {
	return fmt.Sprintf(`{apiVersion: "incus-ops.io/v1alpha1", kind: Instance, metadata: {name: %s}, spec: {placement: {member: %s}, powerState: Unmanaged, `+
		`incus: {type: container, source: {type: image, protocol: oci, server: "https://registry.example", alias: "demo@sha256:%s"}}}}`,
		name, member, strings.Repeat("a", 64))
}

func ready(status actionStatus) bool { return status.Ready }

func isPost(path string) func(memberRequest) bool {
	return func(request memberRequest) bool { return request.method == http.MethodPost && request.path == path }
}

func TestClusterQueueCreatesInstanceAndVolumeOnMemberBThroughMemberBsAddress(t *testing.T) {
	f := newFakeMembers(t, true)
	c := newClusterQueue(t, f, nil, ociInstanceDoc("app-b", "node-b"), volumeDoc("data", "node-b"))
	c.run(t)
	members := memberFixture()
	c.status(t, nativeID(instanceKey("app-b")), ready)
	c.status(t, nativeID(volumeOn("data", members[1])), ready)

	want := []memberRequest{{"node-b", http.MethodPost, "/1.0/instances", "node-b"}}
	if got := f.served(isPost("/1.0/instances")); len(got) != 1 || got[0] != want[0] {
		t.Fatalf("instance create sent as %v, want %v", got, want)
	}
	want = []memberRequest{{"node-b", http.MethodPost, "/1.0/storage-pools/local/volumes/custom", "node-b"}}
	if got := f.served(isPost("/1.0/storage-pools/local/volumes/custom")); len(got) != 1 || got[0] != want[0] {
		t.Fatalf("volume create sent as %v, want %v", got, want)
	}
	instance, err := c.store.Get(t.Context(), instanceKey("app-b"))
	if err != nil || instance.Applied == nil || instance.Applied.Member != members[1].ID.String() {
		t.Fatalf("instance operation not pinned to member B: %+v, %v", instance.Applied, err)
	}
	volume, err := c.store.Get(t.Context(), volumeOn("data", members[1]))
	if err != nil || volume.Applied == nil {
		t.Fatalf("volume on member B not applied: %v", err)
	}
}

func TestClusterQueueDefersOnlyTheNodesOfAnUnavailableMember(t *testing.T) {
	f := newFakeMembers(t, true)
	f.set("node-b", "status", "Offline")
	c := newClusterQueue(t, f, nil, ociInstanceDoc("app-a", "node-a"), ociInstanceDoc("app-b", "node-b"))
	c.run(t)
	c.status(t, nativeID(instanceKey("app-a")), ready)
	held := c.status(t, nativeID(instanceKey("app-b")), func(s actionStatus) bool { return s.Reason != "" })
	if held.Ready || held.Reason != "member_unavailable" {
		t.Fatalf("instance on the offline member: %+v", held)
	}
	if got := f.served(func(r memberRequest) bool { return r.server == "node-b" }); len(got) != 0 {
		t.Fatalf("offline member was contacted: %v", got)
	}
	if got := f.served(isPost("/1.0/instances")); len(got) != 1 || got[0].server != "node-a" || got[0].target != "node-a" {
		t.Fatalf("member A's create was not dispatched to it: %v", got)
	}
	entry, err := c.store.Get(t.Context(), instanceKey("app-b"))
	if err != nil || entry.Pending != nil || entry.Applied != nil {
		t.Fatalf("deferred instance left a journal record: %+v, %v", entry, err)
	}
}

func TestClusterQueueHoldsBoundInstanceOnOtherMemberAndStagesTheOriginalMembersOnIt(t *testing.T) {
	f := newFakeMembers(t, true)
	c := newClusterQueue(t, f, []string{"app-a", "app-b"}, ociInstanceDoc("app-a", "node-a"), ociInstanceDoc("app-b", "node-b"))
	c.run(t)
	held := c.status(t, nativeID(instanceKey("app-b")), func(s actionStatus) bool { return s.Reason != "" })
	if held.Ready || held.Reason != "member_launch_unavailable" {
		t.Fatalf("bound instance on member B: %+v", held)
	}
	// The original member stages its bound instance as before; without a
	// launcher it then waits for the binding.
	staged := c.status(t, nativeID(instanceKey("app-a")), func(s actionStatus) bool { return s.Reason != "" })
	if staged.Reason != "secret_binding_pending" {
		t.Fatalf("bound instance on the original member: %+v", staged)
	}
	if got := f.served(isPost("/1.0/instances")); len(got) != 1 || got[0].server != "node-a" || got[0].target != "node-a" {
		t.Fatalf("only the original member's bound instance may be staged, and on it: %v", got)
	}
	members := memberFixture()
	entry, err := c.store.Get(t.Context(), instanceKey("app-a"))
	if err != nil || entry.Applied == nil || entry.Applied.Member != members[0].ID.String() {
		t.Fatalf("staged instance not pinned to the original member: %+v, %v", entry.Applied, err)
	}
	if entry, err := c.store.Get(t.Context(), instanceKey("app-b")); err != nil || entry.Applied != nil || entry.Pending != nil {
		t.Fatalf("held bound instance left a journal record: %+v, %v", entry, err)
	}
}

func TestClusterApplierRejectsAnotherMembersVolumeAndUnboundUse(t *testing.T) {
	f := newFakeMembers(t, true)
	c := newClusterQueue(t, f, nil, volumeDoc("data", "node-b"))
	members := memberFixture()
	volume := c.active.graph.nodes[nativeID(volumeOn("data", members[1]))].volume
	if err := c.queue.applier.Volume(t.Context(), *volume, c.active.Revision); !errors.Is(err, reconcile.ErrGuard) {
		t.Fatalf("applier without a member wrote: %v", err)
	}
	onA, err := c.queue.on(t.Context(), c.queue.applier, members[0].ID.String())
	if err != nil {
		t.Fatal(err)
	}
	if err := onA.Volume(t.Context(), *volume, c.active.Revision); !errors.Is(err, reconcile.ErrGuard) {
		t.Fatalf("member A's applier accepted member B's volume: %v", err)
	}
	if _, err := c.queue.writerOn(t.Context(), uuid.NewString()); !errors.Is(err, errMemberRejected) {
		t.Fatalf("unenrolled member resolved: %v", err)
	}
	if got := f.served(func(r memberRequest) bool { return r.method != http.MethodGet }); len(got) != 0 {
		t.Fatalf("rejected writes reached Incus: %v", got)
	}
}

func TestStandaloneQueueKeepsItsOneWriterAndRejectsMemberRouting(t *testing.T) {
	f := newFakeMembers(t, false)
	client, err := incusapi.Connect(t.Context(), f.config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	w, err := incusapi.NewWriter(client)
	if err != nil {
		t.Fatal(err)
	}
	store, err := journal.Initialize(t.Context(), filepath.Join(t.TempDir(), "journal"), journal.Binding{Controller: uuid.New(), Server: uuid.New(), Source: uuid.New()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	cfg := Config{Apply: true}
	q := newWorkQueue(cfg, state.WrapCore(inmem.NewState()), store, w, nil)
	if err := q.buildAppliers(cfg, reconcile.Options{}); err != nil {
		t.Fatal(err)
	}
	if bound, err := q.on(t.Context(), q.applier, ""); err != nil || bound != q.applier {
		t.Fatalf("standalone applier was rebound: %v", err)
	}
	if native, err := q.writerOn(t.Context(), ""); err != nil || native != w {
		t.Fatalf("standalone writer not used: %v", err)
	}
	if _, err := q.writerOn(t.Context(), memberFixture()[0].ID.String()); !errors.Is(err, errMemberRejected) {
		t.Fatalf("standalone queue routed to a member: %v", err)
	}
	if !q.onOriginal(node{}) || q.memberHold(node{binding: &manifest.InstanceBinding{}}) != nil {
		t.Fatal("standalone node held for a member")
	}
}
