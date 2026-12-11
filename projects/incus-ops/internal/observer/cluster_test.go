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
	"testing"

	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/manifest"
)

// clusterFixture is a cluster of node-a, the endpoint, and node-b. Both are
// enrolled; one server answers for both members.
type clusterFixture struct {
	t         *testing.T
	streams   chan *websocket.Conn
	mu        sync.Mutex
	instances map[string]api.Instance
	volumes   []api.StorageVolume
	enrolled  []manifest.MemberEnrollment
	url       string
}

func newClusterFixture(t *testing.T) *clusterFixture {
	return &clusterFixture{
		t: t, streams: make(chan *websocket.Conn, 12),
		instances: map[string]api.Instance{
			"app-a": {Name: "app-a", Project: projectName, Location: "node-a", StatusCode: api.Stopped},
			"app-b": {Name: "app-b", Project: projectName, Location: "node-b", StatusCode: api.Stopped},
		},
		// Volume names are per member: both members hold "data".
		volumes: []api.StorageVolume{
			{Name: "data", Type: "custom", Location: "node-a"},
			{Name: "data", Type: "custom", Location: "node-b"},
		},
		enrolled: []manifest.MemberEnrollment{{Name: "node-a", ID: enrollment["node-a"]}, {Name: "node-b", ID: enrollment["node-b"]}},
	}
}

func (f *clusterFixture) serve(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	if r.Method != http.MethodGet || query.Get("project") != projectName || r.Header.Get("X-Incus-authenticated") != "true" {
		f.t.Errorf("unexpected request %s %s", r.Method, r.URL)
		nativeReply(w, nil, http.StatusBadRequest)
		return
	}
	target := query.Get("target")
	switch path := r.URL.Path; {
	case path == "/1.0":
		name := "node-a"
		if target != "" {
			name = target
		}
		nativeReply(w, map[string]any{"auth": "trusted", "api_extensions": []string{"instances", "projects", "storage", "network", "clustering"},
			"environment": map[string]any{"server_clustered": true, "server_name": name}}, http.StatusOK)
	case strings.HasPrefix(path, "/1.0/cluster/members/"):
		name := strings.TrimPrefix(path, "/1.0/cluster/members/")
		f.mu.Lock()
		address := f.url
		f.mu.Unlock()
		for _, member := range f.enrolled {
			if member.Name == name {
				nativeReply(w, api.ClusterMember{ServerName: name, URL: address, Status: "Online",
					ClusterMemberPut: api.ClusterMemberPut{Config: map[string]string{"user.incus-ops.enrollment": member.ID.String()}}}, http.StatusOK)
				return
			}
		}
		nativeReply(w, nil, http.StatusNotFound)
	case path == "/1.0/projects/"+projectName:
		nativeReply(w, api.Project{Name: projectName, ProjectPut: api.ProjectPut{Config: api.ConfigMap{
			"features.profiles": "true", "features.storage.volumes": "true"}}}, http.StatusOK)
	case path == "/1.0/profiles":
		nativeReply(w, []api.Profile{{Name: "default"}}, http.StatusOK)
	case path == "/1.0/events":
		socket, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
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
	case path == "/1.0/instances":
		if target != "" {
			f.t.Errorf("instance inventory read through member %q", target)
		}
		f.mu.Lock()
		instances := make([]api.Instance, 0, len(f.instances))
		for _, instance := range f.instances {
			instances = append(instances, instance)
		}
		f.mu.Unlock()
		nativeReply(w, instances, http.StatusOK)
	case strings.HasPrefix(path, "/1.0/instances/"):
		f.mu.Lock()
		instance, found := f.instances[strings.TrimPrefix(path, "/1.0/instances/")]
		f.mu.Unlock()
		if !found {
			nativeReply(w, nil, http.StatusNotFound)
			return
		}
		nativeReply(w, instance, http.StatusOK)
	case path == "/1.0/storage-pools/local/volumes/custom":
		if target != "" {
			f.t.Errorf("volume inventory read through member %q", target)
		}
		f.mu.Lock()
		volumes := f.volumes
		f.mu.Unlock()
		nativeReply(w, volumes, http.StatusOK)
	default:
		f.t.Errorf("unexpected route %s", r.URL)
		nativeReply(w, nil, http.StatusBadRequest)
	}
}

func (f *clusterFixture) setInstance(instance api.Instance) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.instances[instance.Name] = instance
}

func startClusterObserver(t *testing.T, f *clusterFixture) (state.State, <-chan resource.ID) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	server := httptest.NewTLSServer(http.HandlerFunc(f.serve))
	t.Cleanup(server.Close)
	f.mu.Lock()
	f.url = server.URL
	f.mu.Unlock()
	cert := server.TLS.Certificates[0]
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]})
	keyDER, err := x509.MarshalPKCS8PrivateKey(cert.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	cluster, err := incusapi.ConnectCluster(ctx, incusapi.Config{
		Endpoint: server.URL, Project: projectName, ServerCertPEM: string(certPEM), ClientCertPEM: string(certPEM),
		ClientKeyPEM: string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})),
	}, f.enrolled)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cluster.Close)
	obs, err := NewCluster(cluster, Options{Pools: []string{"local"}})
	if err != nil {
		t.Fatal(err)
	}
	return runObserver(t, ctx, cancel, obs)
}

var enrollment = map[string]uuid.UUID{
	"node-a": uuid.MustParse("aaaaaaaa-0000-4000-8000-000000000001"),
	"node-b": uuid.MustParse("bbbbbbbb-0000-4000-8000-000000000002"),
}

// memberScope keys a member's scope by its enrollment ID, as the graph does.
func memberScope(kind resource.Type, pool, member string) Scope {
	scope := Scope{Project: projectName, Kind: kind, Pool: pool}
	if member != "" {
		scope.Member = enrollment[member].String()
	}
	return scope
}

func sendFrom(t *testing.T, stream *websocket.Conn, location, action, name string) {
	t.Helper()
	payload, err := json.Marshal(api.EventLifecycle{Action: action, Source: fmt.Sprintf("/1.0/instances/%s?project=%s", name, projectName)})
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.WriteJSON(api.Event{Type: "lifecycle", Project: projectName, Location: location, Metadata: payload}); err != nil {
		t.Fatal(err)
	}
}

func exists(t *testing.T, st state.State, key Key) bool {
	t.Helper()
	_, err := st.Get(t.Context(), key.Pointer())
	if err != nil && !state.IsNotFoundError(err) {
		t.Fatal(err)
	}
	return err == nil
}

func TestClusterObserverAttributesInventoryToMembersByLocation(t *testing.T) {
	f := newClusterFixture(t)
	st, _ := startClusterObserver(t, f)
	next(t, f.streams)
	for _, member := range []string{"node-a", "node-b"} {
		for _, scope := range []Scope{memberScope(InstanceType, "", member), memberScope(VolumeType, "local", member)} {
			await(t, func() bool { return coverageOf(t, st, scope).Complete })
		}
		if !exists(t, st, Key{memberScope(VolumeType, "local", member), "data"}) {
			t.Fatalf("volume data on %s not observed", member)
		}
	}
	if !exists(t, st, Key{memberScope(InstanceType, "", "node-a"), "app-a"}) || !exists(t, st, Key{memberScope(InstanceType, "", "node-b"), "app-b"}) {
		t.Fatal("instances not observed on their members")
	}
	if exists(t, st, Key{memberScope(InstanceType, "", "node-a"), "app-b"}) || exists(t, st, Key{memberScope(InstanceType, "", ""), "app-b"}) {
		t.Fatal("instance observed outside its member")
	}
	await(t, func() bool { return coverageOf(t, st, memberScope(ProfileType, "", "")).Complete })
	// The graph routes by the same ID: the enrollment ID after "@".
	if id := (Key{memberScope(InstanceType, "", "node-b"), "app-b"}).Pointer().ID(); id != projectName+"//app-b@"+enrollment["node-b"].String() {
		t.Fatalf("instance observation ID %s", id)
	}
}

func TestClusterObserverHoldsOnlyTheMemberWhoseInventoryFailed(t *testing.T) {
	f := newClusterFixture(t)
	// Incus renders an instance it cannot reach on an offline member as an
	// Error placeholder.
	f.instances["app-b"] = api.Instance{Name: "app-b", Project: projectName, Location: "node-b", StatusCode: api.Error}
	st, _ := startClusterObserver(t, f)
	next(t, f.streams)
	await(t, func() bool { return coverageOf(t, st, memberScope(InstanceType, "", "node-a")).Complete })
	held := coverageOf(t, st, memberScope(InstanceType, "", "node-b"))
	if held.Complete || !held.Connected || held.Reason != "member_incomplete" {
		t.Fatalf("node-b instance coverage %+v", held)
	}
	for _, member := range []string{"node-a", "node-b"} {
		if !coverageOf(t, st, memberScope(VolumeType, "local", member)).Complete {
			t.Fatalf("%s volume coverage held by an instance failure", member)
		}
	}
}

func TestClusterObserverHoldsInstanceCoverageForAnUnenrolledLocation(t *testing.T) {
	f := newClusterFixture(t)
	// An instance on an unenrolled member still claims its project-wide
	// name. A volume there is outside coverage.
	f.instances["stray"] = api.Instance{Name: "stray", Project: projectName, Location: "node-z", StatusCode: api.Stopped}
	f.volumes = append(f.volumes, api.StorageVolume{Name: "stray", Type: "custom", Location: "node-z"})
	st, _ := startClusterObserver(t, f)
	next(t, f.streams)
	for _, member := range []string{"node-a", "node-b"} {
		await(t, func() bool { return coverageOf(t, st, memberScope(VolumeType, "local", member)).Complete })
		if report := coverageOf(t, st, memberScope(InstanceType, "", member)); report.Complete || report.Reason != "unknown_location" {
			t.Fatalf("%s instance coverage %+v", member, report)
		}
	}
}

func TestClusterObserverRefreshesTheEventsMemberAndRereadsUnattributedEvents(t *testing.T) {
	f := newClusterFixture(t)
	st, _ := startClusterObserver(t, f)
	stream := next(t, f.streams)
	onB := Key{memberScope(InstanceType, "", "node-b"), "app-b"}
	await(t, func() bool { return coverageOf(t, st, onB.Scope).Complete })

	resyncs := coverageOf(t, st, onB.Scope).Resyncs

	f.setInstance(api.Instance{Name: "app-b", Project: projectName, Location: "node-b", StatusCode: api.Frozen})
	sendFrom(t, stream, "node-b", api.EventLifecycleInstancePaused, "app-b")
	await(t, func() bool { return powerOf(t, st, onB) == api.Frozen })

	// A new instance announced by its member appears under that member.
	f.setInstance(api.Instance{Name: "app-c", Project: projectName, Location: "node-a", StatusCode: api.Stopped})
	sendFrom(t, stream, "node-a", api.EventLifecycleInstanceCreated, "app-c")
	await(t, func() bool { return exists(t, st, Key{memberScope(InstanceType, "", "node-a"), "app-c"}) })
	if coverageOf(t, st, onB.Scope).Resyncs != resyncs {
		t.Fatal("an attributed event reread the inventory")
	}

	for _, location := range []string{"", "node-z"} {
		resyncs := coverageOf(t, st, onB.Scope).Resyncs
		sendFrom(t, stream, location, api.EventLifecycleInstanceUpdated, "app-b")
		await(t, func() bool { return coverageOf(t, st, onB.Scope).Resyncs > resyncs })
	}
}
