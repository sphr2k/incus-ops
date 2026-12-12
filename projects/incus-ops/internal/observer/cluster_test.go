package observer

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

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
	// volumeLists counts volume inventory reads.
	volumeLists int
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
	case path == "/1.0/storage-pools/local/volumes/custom":
		if target != "" {
			f.t.Errorf("volume inventory read through member %q", target)
		}
		f.mu.Lock()
		volumes := f.volumes
		f.volumeLists++
		f.mu.Unlock()
		nativeReply(w, volumes, http.StatusOK)
	default:
		// A cluster observer has no single reads: they would wait on the
		// member that holds the object.
		f.t.Errorf("unexpected route %s", r.URL)
		nativeReply(w, nil, http.StatusBadRequest)
	}
}

func (f *clusterFixture) setVolumes(volumes ...api.StorageVolume) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.volumes = volumes
}

func (f *clusterFixture) volumeReads() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.volumeLists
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
	obs.memberRetry = 50 * time.Millisecond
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

func sendFrom(t *testing.T, stream *websocket.Conn, location, action, source string) {
	t.Helper()
	payload, err := json.Marshal(api.EventLifecycle{Action: action, Source: source + "?project=" + projectName})
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.WriteJSON(api.Event{Type: "lifecycle", Project: projectName, Location: location, Metadata: payload}); err != nil {
		t.Fatal(err)
	}
}

func instanceSource(name string) string { return "/1.0/instances/" + name }
func volumeSource(name string) string   { return "/1.0/storage-pools/local/volumes/custom/" + name }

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

func TestClusterObserverHoldsOnlyTheMemberWhoseInventoryFailedUntilItRecovers(t *testing.T) {
	f := newClusterFixture(t)
	// Incus renders an instance it cannot reach on an offline member as an
	// Error placeholder.
	f.instances["app-b"] = api.Instance{Name: "app-b", Project: projectName, Location: "node-b", StatusCode: api.Error}
	st, _ := startClusterObserver(t, f)
	next(t, f.streams)
	onB := memberScope(InstanceType, "", "node-b")
	await(t, func() bool { return coverageOf(t, st, memberScope(InstanceType, "", "node-a")).Complete })
	held := coverageOf(t, st, onB)
	if held.Complete || !held.Connected || held.Reason != "member_incomplete" {
		t.Fatalf("node-b instance coverage %+v", held)
	}
	for _, member := range []string{"node-a", "node-b"} {
		if !coverageOf(t, st, memberScope(VolumeType, "local", member)).Complete {
			t.Fatalf("%s volume coverage held by an instance failure", member)
		}
	}
	// The held scope is retried without an event and recovers on its own.
	f.setInstance(api.Instance{Name: "app-b", Project: projectName, Location: "node-b", StatusCode: api.Stopped})
	await(t, func() bool { return coverageOf(t, st, onB).Complete && exists(t, st, Key{onB, "app-b"}) })
}

func TestClusterObserverEventFailureOnOneMemberKeepsTheOthersCovered(t *testing.T) {
	f := newClusterFixture(t)
	st, _ := startClusterObserver(t, f)
	stream := next(t, f.streams)
	onA, onB := memberScope(InstanceType, "", "node-a"), memberScope(InstanceType, "", "node-b")
	await(t, func() bool { return coverageOf(t, st, onA).Complete && coverageOf(t, st, onB).Complete })
	before := coverageOf(t, st, onA)

	// node-b goes offline while its instance changes.
	f.setInstance(api.Instance{Name: "app-b", Project: projectName, Location: "node-b", StatusCode: api.Error})
	sendFrom(t, stream, "node-b", api.EventLifecycleInstanceUpdated, instanceSource("app-b"))
	await(t, func() bool { return coverageOf(t, st, onB).Reason == "member_incomplete" })
	if report := coverageOf(t, st, onA); !report.Complete || report.Failures != before.Failures || report.Resyncs != before.Resyncs {
		t.Fatalf("node-a coverage disturbed: %+v", report)
	}
	if powerOf(t, st, Key{onB, "app-b"}) != api.Stopped {
		t.Fatal("held member lost its last observation")
	}
	select {
	case <-f.streams:
		t.Fatal("a member failure restarted the observer")
	default:
	}

	f.setInstance(api.Instance{Name: "app-b", Project: projectName, Location: "node-b", StatusCode: api.Frozen})
	await(t, func() bool { return coverageOf(t, st, onB).Complete && powerOf(t, st, Key{onB, "app-b"}) == api.Frozen })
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
		// The scopes of one inventory are published one after the other.
		await(t, func() bool {
			return coverageOf(t, st, memberScope(VolumeType, "local", member)).Complete &&
				coverageOf(t, st, memberScope(InstanceType, "", member)).Reason == "unknown_location"
		})
		if report := coverageOf(t, st, memberScope(InstanceType, "", member)); report.Complete {
			t.Fatalf("%s instance coverage %+v", member, report)
		}
	}
}

func TestClusterObserverRereadsTheKindOnEventsAndFollowsMoves(t *testing.T) {
	f := newClusterFixture(t)
	st, _ := startClusterObserver(t, f)
	stream := next(t, f.streams)
	onA, onB := memberScope(InstanceType, "", "node-a"), memberScope(InstanceType, "", "node-b")
	profiles := memberScope(ProfileType, "", "")
	await(t, func() bool { return coverageOf(t, st, onB).Complete && coverageOf(t, st, profiles).Complete })
	resyncs := coverageOf(t, st, profiles).Resyncs

	f.setInstance(api.Instance{Name: "app-b", Project: projectName, Location: "node-b", StatusCode: api.Frozen})
	sendFrom(t, stream, "node-b", api.EventLifecycleInstancePaused, instanceSource("app-b"))
	await(t, func() bool { return powerOf(t, st, Key{onB, "app-b"}) == api.Frozen })

	// The event names no location, or the wrong one; the list follows the move.
	for _, location := range []string{"", "node-z"} {
		moved := api.Instance{Name: "app-b", Project: projectName, Location: "node-a", StatusCode: api.Stopped}
		from, to := onB, onA
		if location == "node-z" {
			moved.Location, from, to = "node-b", onA, onB
		}
		f.setInstance(moved)
		sendFrom(t, stream, location, api.EventLifecycleInstanceUpdated, instanceSource("app-b"))
		await(t, func() bool { return exists(t, st, Key{to, "app-b"}) && !exists(t, st, Key{from, "app-b"}) })
	}
	if coverageOf(t, st, profiles).Resyncs != resyncs {
		t.Fatal("an instance event ran a full resync")
	}
}

func TestClusterObserverFullResyncReplacesOneMembersVolumeOnly(t *testing.T) {
	f := newClusterFixture(t)
	st, _ := startClusterObserver(t, f)
	stream := next(t, f.streams)
	onA, onB := Key{memberScope(VolumeType, "local", "node-a"), "data"}, Key{memberScope(VolumeType, "local", "node-b"), "data"}
	await(t, func() bool { return exists(t, st, onA) && exists(t, st, onB) })
	profiles := memberScope(ProfileType, "", "")
	resyncs := coverageOf(t, st, profiles).Resyncs

	f.setVolumes(api.StorageVolume{Name: "data", Type: "custom", Location: "node-b"})
	// Cluster topology events reread everything.
	sendFrom(t, stream, "node-a", "cluster-member-updated", "/1.0/cluster/members/node-a")
	await(t, func() bool { return coverageOf(t, st, profiles).Resyncs > resyncs })
	await(t, func() bool { return !exists(t, st, onA) })
	if !exists(t, st, onB) || !coverageOf(t, st, onA.Scope).Complete || !coverageOf(t, st, onB.Scope).Complete {
		t.Fatal("full resync lost the other member's volume or coverage")
	}
}

func TestClusterObserverIgnoresVolumeEventsFromAnUnenrolledMember(t *testing.T) {
	f := newClusterFixture(t)
	st, _ := startClusterObserver(t, f)
	stream := next(t, f.streams)
	onB := Key{memberScope(InstanceType, "", "node-b"), "app-b"}
	await(t, func() bool {
		return coverageOf(t, st, onB.Scope).Complete && coverageOf(t, st, memberScope(VolumeType, "local", "node-a")).Complete
	})
	reads := f.volumeReads()

	sendFrom(t, stream, "node-z", api.EventLifecycleStorageVolumeCreated, volumeSource("stray"))
	// An observable instance change after it proves the volume event was handled.
	f.setInstance(api.Instance{Name: "app-b", Project: projectName, Location: "node-b", StatusCode: api.Frozen})
	sendFrom(t, stream, "node-b", api.EventLifecycleInstancePaused, instanceSource("app-b"))
	await(t, func() bool { return powerOf(t, st, onB) == api.Frozen })
	if got := f.volumeReads(); got != reads {
		t.Fatalf("volume inventory reread %d times for an unenrolled member", got-reads)
	}

	// The same event from an enrolled member rereads the pool.
	sendFrom(t, stream, "node-a", api.EventLifecycleStorageVolumeCreated, volumeSource("data"))
	await(t, func() bool { return f.volumeReads() > reads })
}
