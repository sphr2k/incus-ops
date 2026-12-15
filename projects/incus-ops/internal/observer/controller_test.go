package observer

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cosi-project/runtime/pkg/controller"
	cosi "github.com/cosi-project/runtime/pkg/controller/runtime"
	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/gorilla/websocket"
	"github.com/lxc/incus/v7/shared/api"
	"go.uber.org/zap"

	"github.com/sphr2k/incus-ops/internal/incusapi"
)

const projectName = "observer-test"

var instanceScope = Scope{Project: projectName, Kind: InstanceType, Pool: ""}
var service = Key{instanceScope, "service"}

type mappedProbe struct{ keys chan resource.ID }

func (p mappedProbe) Name() string { return "ObserveMappedInstances" }
func (p mappedProbe) Settings() controller.QSettings {
	return controller.QSettings{Inputs: []controller.Input{
		{Namespace: Namespace, Type: InstanceType, Kind: controller.InputQMapped},
		{Namespace: Namespace, Type: "Intents", Kind: controller.InputQPrimary},
	}}
}
func (p mappedProbe) MapInput(_ context.Context, _ *zap.Logger, _ controller.QRuntime, input controller.ReducedResourceMetadata) ([]resource.Pointer, error) {
	return []resource.Pointer{resource.NewMetadata(Namespace, "Intents", input.ID(), resource.VersionUndefined)}, nil
}
func (p mappedProbe) Reconcile(ctx context.Context, _ *zap.Logger, _ controller.QRuntime, input resource.Pointer) error {
	select {
	case p.keys <- input.ID():
	case <-ctx.Done():
	}
	return nil
}

type fixture struct {
	t             *testing.T
	streams       chan *websocket.Conn
	mu            sync.Mutex
	instances     map[string]api.Instance
	listStatus    int
	getStatus     int
	gets          atomic.Int64
	lists         atomic.Int64
	streamCount   atomic.Int64
	firstList     chan struct{}
	releaseList   chan struct{}
	listFault     atomic.Int32
	faultKind     resource.Type
	networkState  map[string]*api.InstanceState
	networkStatus int
}

const (
	nullInventory = iota + 1
	nullInventoryEntry
	emptyInventory
)

func (f *fixture) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet || r.URL.Query().Get("project") != projectName || r.Header.Get("X-Incus-authenticated") != "true" {
		f.t.Errorf("unexpected request %s %s", r.Method, r.URL)
		nativeReply(w, nil, http.StatusBadRequest)
		return
	}
	switch r.URL.Path {
	case "/1.0":
		nativeReply(w, map[string]any{"auth": "trusted", "api_extensions": []string{"instances", "projects", "storage", "network"}}, http.StatusOK)
	case "/1.0/projects/" + projectName:
		config := api.ConfigMap{"features.profiles": "true", "features.storage.volumes": "true"}
		if f.faultKind == NetworkType {
			config["features.networks"] = "true"
		}
		nativeReply(w, api.Project{
			Name:       projectName,
			ProjectPut: api.ProjectPut{Config: config},
		}, http.StatusOK)
	case "/1.0/profiles":
		f.replyInventory(w, ProfileType, []api.Profile{{Name: "default"}})
	case "/1.0/storage-pools/test-pool/volumes/custom":
		f.replyInventory(w, VolumeType, []api.StorageVolume{{Name: "scratch", Type: "custom"}})
	case "/1.0/networks":
		if r.URL.Query().Get("recursion") != "" {
			f.t.Errorf("expected network links before reading individual networks: %s", r.URL)
		}
		f.replyInventory(w, NetworkType, []string{"/1.0/networks/isolated"})
	case "/1.0/networks/isolated":
		nativeReply(w, api.Network{Name: "isolated", Type: "bridge", Managed: true}, http.StatusOK)
	case "/1.0/events":
		// Count the subscription before the handshake completes: the client
		// may list the inventory as soon as it has the upgrade response.
		f.streamCount.Add(1)
		upgrader := websocket.Upgrader{}
		socket, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			f.t.Errorf("upgrade: %v", err)
			return
		}
		defer func() { _ = socket.Close() }()
		select {
		case f.streams <- socket:
		case <-r.Context().Done():
			return
		}
		_, _, _ = socket.ReadMessage()
	case "/1.0/instances":
		if f.streamCount.Load() == 0 {
			f.t.Error("inventory started before subscription")
		}
		f.mu.Lock()
		status := f.listStatus
		instances := make([]api.Instance, 0, len(f.instances))
		for _, instance := range f.instances {
			instances = append(instances, instance)
		}
		f.mu.Unlock()
		if f.lists.Add(1) == 1 && f.firstList != nil {
			close(f.firstList)
			select {
			case <-f.releaseList:
			case <-r.Context().Done():
				return
			}
		}
		if status == http.StatusOK {
			f.replyInventory(w, InstanceType, instances)
		} else {
			nativeReply(w, nil, status)
		}
	default:
		if name, ok := strings.CutPrefix(r.URL.Path, "/1.0/instances/"); ok {
			if instance, found := strings.CutSuffix(name, "/state"); found {
				f.mu.Lock()
				status := f.networkStatus
				live := f.networkState[instance]
				f.mu.Unlock()
				if status == 0 {
					status = http.StatusOK
				}
				nativeReply(w, live, status)
				return
			}
			f.gets.Add(1)
			f.mu.Lock()
			status := f.getStatus
			instance, found := f.instances[name]
			f.mu.Unlock()
			if !found && status == http.StatusOK {
				status = http.StatusNotFound
			}
			nativeReply(w, instance, status)
			return
		}
		f.t.Errorf("unexpected route %s", r.URL)
		nativeReply(w, nil, http.StatusBadRequest)
	}
}

func (f *fixture) replyInventory(w http.ResponseWriter, kind resource.Type, entries any) {
	if kind == f.faultKind {
		switch f.listFault.Load() {
		case nullInventory:
			entries = nil
		case nullInventoryEntry:
			entries = json.RawMessage(`[null]`)
		case emptyInventory:
			entries = json.RawMessage(`[]`)
		}
	}
	nativeReply(w, entries, http.StatusOK)
}

func nativeReply(w http.ResponseWriter, metadata any, status int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if status == http.StatusOK {
		_ = json.NewEncoder(w).Encode(map[string]any{"type": "sync", "metadata": metadata})
	} else {
		_ = json.NewEncoder(w).Encode(map[string]any{"type": "error", "error_code": status, "error": http.StatusText(status)})
	}
}

func startObserver(t *testing.T, f *fixture, options Options) (state.State, <-chan resource.ID) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	server := httptest.NewTLSServer(http.HandlerFunc(f.serve))
	t.Cleanup(server.Close)
	cert := server.TLS.Certificates[0]
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]})
	keyDER, err := x509.MarshalPKCS8PrivateKey(cert.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	client, err := incusapi.Connect(ctx, incusapi.Config{
		Endpoint: server.URL, Project: projectName,
		ServerCertPEM: string(certPEM), ClientCertPEM: string(certPEM), ClientKeyPEM: string(keyPEM),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)

	obs, err := New(client, options)
	if err != nil {
		t.Fatal(err)
	}
	return runObserver(t, ctx, cancel, obs)
}

// runObserver runs the controller and a probe of its instance outputs until
// the test ends.
func runObserver(t *testing.T, ctx context.Context, cancel context.CancelFunc, obs *Controller) (state.State, <-chan resource.ID) {
	t.Helper()
	observations := state.WrapCore(inmem.NewState())
	engine, err := cosi.NewRuntime(observations, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	obs.retryMin, obs.retryMax = 80*time.Millisecond, 120*time.Millisecond
	if err := engine.RegisterController(obs); err != nil {
		t.Fatal(err)
	}
	keys := make(chan resource.ID, 64)
	if err := engine.RegisterQController(mappedProbe{keys}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- engine.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("COSI runtime: %v", err)
			}
		case <-time.After(4 * time.Second):
			t.Error("COSI runtime did not stop")
		}
	})
	return observations, keys
}

func newFixture(t *testing.T) *fixture {
	return &fixture{
		t: t, streams: make(chan *websocket.Conn, 12),
		instances:  map[string]api.Instance{"service": {Name: "service", Project: projectName, StatusCode: api.Stopped}},
		listStatus: http.StatusOK, getStatus: http.StatusOK,
	}
}

func next[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case item := <-ch:
		return item
	case <-time.After(4 * time.Second):
		t.Fatal("timed out receiving test event")
		var zero T
		return zero
	}
}

func await(t *testing.T, predicate func() bool) {
	t.Helper()
	deadline := time.After(4 * time.Second)
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for !predicate() {
		select {
		case <-deadline:
			t.Fatal("timed out waiting for observation")
		case <-ticker.C:
		}
	}
}

func coverageOf(t *testing.T, st state.State, scope Scope) CoverageSpec {
	t.Helper()
	item, err := st.Get(t.Context(), scope.CoveragePointer())
	if state.IsNotFoundError(err) {
		return CoverageSpec{}
	}
	if err != nil {
		t.Fatal(err)
	}
	return *item.(*Coverage).TypedSpec()
}

func powerOf(t *testing.T, st state.State, key Key) api.StatusCode {
	t.Helper()
	item, err := st.Get(t.Context(), key.Pointer())
	if state.IsNotFoundError(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return item.(*ObservedInstance).TypedSpec().Power
}

func send(t *testing.T, stream *websocket.Conn, action, name string, detail map[string]any) {
	t.Helper()
	payload, err := json.Marshal(api.EventLifecycle{
		Action: action, Source: fmt.Sprintf("/1.0/instances/%s?project=%s", name, projectName), Context: detail,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.WriteJSON(api.Event{Type: "lifecycle", Project: projectName, Metadata: payload}); err != nil {
		t.Fatal(err)
	}
}

func TestObserverBootstrapTargetedReadsAndRecovery(t *testing.T) {
	f := newFixture(t)
	f.firstList, f.releaseList = make(chan struct{}), make(chan struct{})
	st, mapped := startObserver(t, f, Options{Pools: []string{"test-pool"}})
	stream := next(t, f.streams)
	next(t, f.firstList)
	if report := coverageOf(t, st, instanceScope); report.Complete {
		t.Fatal("coverage complete before the first list")
	}
	f.mu.Lock()
	f.instances["service"] = api.Instance{Name: "service", Project: projectName, StatusCode: api.Running}
	f.mu.Unlock()
	send(t, stream, api.EventLifecycleInstanceStarted, "service", nil)
	close(f.releaseList)
	await(t, func() bool {
		return coverageOf(t, st, instanceScope).Complete && powerOf(t, st, service) == api.Running
	})
	await(t, func() bool {
		report := coverageOf(t, st, Scope{Project: projectName, Kind: NetworkType, Pool: ""})
		return report.Connected && !report.Complete && report.Reason == "inherited_scope"
	})
	for _, scope := range []Scope{{Project: projectName, Kind: ProfileType}, {Project: projectName, Kind: VolumeType, Pool: "test-pool"}} {
		await(t, func() bool { return coverageOf(t, st, scope).Complete })
	}
	// The first inventory or the subsequent event must enqueue the mapped
	// intent on the same native key. A repeat of the same state is a no-op.
	if got := next(t, mapped); got != service.Pointer().ID() {
		t.Fatalf("mapped key = %q", got)
	}
	before, err := st.Get(t.Context(), service.Pointer())
	if err != nil {
		t.Fatal(err)
	}
	gets := f.gets.Load()
	send(t, stream, api.EventLifecycleInstanceStarted, "service", nil)
	await(t, func() bool { return f.gets.Load() > gets })

	f.mu.Lock()
	f.instances["service"] = api.Instance{Name: "service", Project: projectName, StatusCode: api.Running,
		InstancePut: api.InstancePut{Config: api.ConfigMap{"volatile.test": "changed"}}}
	f.mu.Unlock()
	gets = f.gets.Load()
	send(t, stream, api.EventLifecycleInstanceUpdated, "service", nil)
	await(t, func() bool { return f.gets.Load() > gets })
	after, err := st.Get(t.Context(), service.Pointer())
	if err != nil || !before.Metadata().Version().Equal(after.Metadata().Version()) {
		t.Fatalf("unchanged or volatile event advanced the observation: %v", err)
	}

	// Rename uses two targeted GETs and authorized 404 is the only
	// disappearance signal used on this path.
	f.mu.Lock()
	delete(f.instances, "service")
	f.instances["new-name"] = api.Instance{Name: "new-name", Project: projectName, StatusCode: api.Running}
	f.mu.Unlock()
	send(t, stream, api.EventLifecycleInstanceRenamed, "new-name", map[string]any{"old_name": "service"})
	renamed := Key{instanceScope, "new-name"}
	await(t, func() bool { return powerOf(t, st, renamed) == api.Running && powerOf(t, st, service) == 0 })
	if coverageOf(t, st, instanceScope).Resyncs != 1 {
		t.Fatal("targeted events unexpectedly ran a full list")
	}

	f.mu.Lock()
	f.getStatus, f.listStatus = http.StatusForbidden, http.StatusServiceUnavailable
	f.mu.Unlock()
	send(t, stream, api.EventLifecycleInstanceDeleted, "new-name", nil)
	await(t, func() bool { return coverageOf(t, st, instanceScope).Failures > 0 })
	if report := coverageOf(t, st, instanceScope); report.Complete || report.LastSuccess.IsZero() || powerOf(t, st, renamed) != api.Running {
		t.Fatalf("failed read lost stale observation or retained authority: %+v", report)
	}
	next(t, f.streams)
	await(t, func() bool { return f.lists.Load() > 1 })
	f.mu.Lock()
	f.getStatus, f.listStatus = http.StatusOK, http.StatusOK
	delete(f.instances, "new-name")
	f.mu.Unlock()
	await(t, func() bool {
		report := coverageOf(t, st, instanceScope)
		return report.Complete && report.Resyncs >= 2 && powerOf(t, st, renamed) == 0
	})
}

func TestObserverResyncsMissedEventsAndReportsOverflow(t *testing.T) {
	f := newFixture(t)
	st, _ := startObserver(t, f, Options{EventBuffer: 1, ResyncInterval: 300 * time.Millisecond})
	stream := next(t, f.streams)
	await(t, func() bool { return coverageOf(t, st, instanceScope).Complete })
	f.mu.Lock()
	f.instances["service"] = api.Instance{Name: "service", Project: projectName, StatusCode: api.Running}
	f.mu.Unlock()
	await(t, func() bool { return powerOf(t, st, service) == api.Running })
	if coverageOf(t, st, instanceScope).Resyncs < 2 {
		await(t, func() bool { return coverageOf(t, st, instanceScope).Resyncs >= 2 })
	}

	send(t, stream, api.EventLifecycleInstanceRenamed, "other", map[string]any{"old_name": "service"})
	await(t, func() bool { return coverageOf(t, st, instanceScope).Overflows == 1 })
	reconnected := next(t, f.streams)
	await(t, func() bool { return coverageOf(t, st, instanceScope).Complete })
	if err := reconnected.Close(); err != nil {
		t.Fatal(err)
	}
	await(t, func() bool { return coverageOf(t, st, instanceScope).Failures >= 2 })
	next(t, f.streams)
	await(t, func() bool { return coverageOf(t, st, instanceScope).Complete })
}

func TestObserverRejectsPartialInventoryAfterAmbiguousEvent(t *testing.T) {
	f := newFixture(t)
	st, _ := startObserver(t, f, Options{})
	stream := next(t, f.streams)
	await(t, func() bool { return coverageOf(t, st, instanceScope).Complete })
	f.mu.Lock()
	delete(f.instances, "service")
	// Incus puts Error placeholders into an otherwise successful list when
	// an instance cannot be rendered. The entire inventory is inconclusive.
	f.instances["unreadable"] = api.Instance{Name: "unreadable", Project: projectName, StatusCode: api.Error}
	f.mu.Unlock()
	send(t, stream, api.EventLifecycleInstanceRenamed, "unreadable", nil)
	await(t, func() bool { return coverageOf(t, st, instanceScope).Failures > 0 })
	if f.lists.Load() < 2 || f.gets.Load() != 0 || powerOf(t, st, service) != api.Stopped {
		t.Fatal("ambiguous event or partial inventory produced a false absence")
	}
	next(t, f.streams)
	f.mu.Lock()
	delete(f.instances, "unreadable")
	f.mu.Unlock()
	await(t, func() bool {
		return coverageOf(t, st, instanceScope).Complete && powerOf(t, st, service) == 0
	})
}

func TestObserverRejectsNullInventory(t *testing.T) {
	for _, key := range []Key{
		service,
		{Scope{Project: projectName, Kind: ProfileType, Pool: ""}, "default"},
		{Scope{Project: projectName, Kind: VolumeType, Pool: "test-pool"}, "scratch"},
		{Scope{Project: projectName, Kind: NetworkType, Pool: ""}, "isolated"},
	} {
		t.Run(key.Kind, func(t *testing.T) {
			f := newFixture(t)
			f.faultKind = key.Kind
			st, _ := startObserver(t, f, Options{Pools: []string{"test-pool"}})
			stream := next(t, f.streams)
			await(t, func() bool { return coverageOf(t, st, key.Scope).Complete })
			before := coverageOf(t, st, key.Scope)
			if _, err := st.Get(t.Context(), key.Pointer()); err != nil {
				t.Fatal(err)
			}

			f.listFault.Store(nullInventory)
			send(t, stream, api.EventLifecycleInstanceRenamed, "service", nil)
			for _, fault := range []int32{nullInventory, nullInventoryEntry} {
				f.listFault.Store(fault)
				await(t, func() bool {
					coverage := coverageOf(t, st, key.Scope)
					return coverage.Failures > before.Failures || coverage.Resyncs > before.Resyncs
				})
				coverage := coverageOf(t, st, key.Scope)
				if coverage.Complete || !coverage.LastSuccess.Equal(before.LastSuccess) {
					t.Fatal("null metadata or entry was treated as a complete inventory")
				}
				if _, err := st.Get(t.Context(), key.Pointer()); err != nil {
					t.Fatalf("null metadata or entry removed the previous observation: %v", err)
				}
				before = coverage
			}

			f.listFault.Store(emptyInventory)
			await(t, func() bool { return coverageOf(t, st, key.Scope).Complete })
			if _, err := st.Get(t.Context(), key.Pointer()); !state.IsNotFoundError(err) {
				t.Fatalf("authorized empty list retained the previous observation: %v", err)
			}
		})
	}
}

func TestFileReadDoesNotInvalidateInventory(t *testing.T) {
	volumeScope := Scope{Project: projectName, Kind: VolumeType, Pool: "test-pool"}
	controller := Controller{project: projectName, byScope: map[Scope]inventoryScope{instanceScope: {}, volumeScope: {}}}
	for _, tc := range []struct{ action, source string }{
		{api.EventLifecycleInstanceFileRetrieved, "/1.0/instances/service"},
		{api.EventLifecycleStorageVolumeFileRetrieved, "/1.0/storage-pools/test-pool/volumes/custom/scratch"},
	} {
		metadata, err := json.Marshal(api.EventLifecycle{Action: tc.action, Source: tc.source})
		if err != nil {
			t.Fatal(err)
		}
		keys, lists, resync := controller.route(api.Event{Type: api.EventTypeLifecycle, Project: projectName, Metadata: metadata})
		if resync || len(keys) != 0 || len(lists) != 0 {
			t.Fatalf("%s invalidated inventory", tc.action)
		}
	}
}

func TestObserverRuntimeAddressRefreshAndFailureIsolation(t *testing.T) {
	f := newFixture(t)
	f.instances["service"] = api.Instance{
		Name: "service", Project: projectName, StatusCode: api.Running,
		ExpandedDevices: api.DevicesMap{"nic-key": {"type": "nic", "name": "eth0", "network": "shared"}},
	}
	f.networkState = make(map[string]*api.InstanceState)
	setAddress := func(address string, status int) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.networkStatus = status
		f.networkState["service"] = &api.InstanceState{StatusCode: api.Running, Network: map[string]api.InstanceStateNetwork{
			"eth0": {State: "up", Addresses: []api.InstanceStateNetworkAddress{
				{Family: "inet", Address: address, Netmask: "24", Scope: "global"},
			}},
		}}
	}
	st, _ := startObserver(t, f, Options{NetworkRefreshInterval: 100 * time.Millisecond})
	stream := next(t, f.streams)
	scope := Scope{Project: projectName, Kind: InstanceType}
	key := Key{scope, "service"}
	current := func() InstanceSpec {
		item, err := st.Get(t.Context(), key.Pointer())
		if state.IsNotFoundError(err) {
			return InstanceSpec{}
		}
		if err != nil {
			t.Fatal(err)
		}
		return *item.(*ObservedInstance).TypedSpec()
	}
	firstAddress := func() string {
		item := current()
		if item.Network.State != NetworkKnown || len(item.Network.Attachments) != 1 || len(item.Network.Attachments[0].Addresses) != 1 {
			return ""
		}
		return item.Network.Attachments[0].Addresses[0].Prefix.Addr().String()
	}

	await(t, func() bool { return coverageOf(t, st, scope).Complete })
	if got := current().Network.State; got != NetworkUnknown {
		t.Fatalf("missing NIC state: %q", got)
	}
	setAddress("10.0.0.10", http.StatusOK)
	await(t, func() bool { return firstAddress() == "10.0.0.10" })
	before := current()
	setAddress("10.0.0.11", http.StatusOK)
	await(t, func() bool { return firstAddress() == "10.0.0.11" })
	if after := current(); after.Digest != before.Digest || after.Network.Attachments[0].Project != api.ProjectDefaultName {
		t.Fatalf("IP refresh changed the configuration digest or scope: %+v", after)
	}
	setAddress("10.0.0.11", http.StatusForbidden)
	await(t, func() bool { return current().Network.State == NetworkUnknown })
	if !coverageOf(t, st, scope).Complete {
		t.Fatal("runtime-state failure invalidated configuration coverage")
	}
	f.mu.Lock()
	stopped := f.instances["service"]
	stopped.StatusCode = api.Stopped
	f.instances["service"] = stopped
	f.mu.Unlock()
	send(t, stream, api.EventLifecycleInstanceStopped, "service", nil)
	await(t, func() bool { return current().Network.State == NetworkNotRunning })
}

func TestObserverRequiresExplicitClusterMember(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nativeReply(w, map[string]any{"auth": "trusted", "environment": map[string]any{"server_clustered": true, "server_name": "node-a"}}, http.StatusOK)
	}))
	t.Cleanup(server.Close)
	cert := server.TLS.Certificates[0]
	certPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]}))
	key, err := x509.MarshalPKCS8PrivateKey(cert.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	cfg := incusapi.Config{Endpoint: server.URL, Project: projectName, ServerCertPEM: certPEM, ClientCertPEM: certPEM, ClientKeyPEM: string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}))}
	for _, member := range []string{"", "node-a"} {
		cfg.ClusterMember = member
		client, err := incusapi.Connect(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(client.Close)
		if _, err := New(client, Options{}); (err == nil) != (member != "") {
			t.Fatalf("member %q: %v", member, err)
		}
	}
}
