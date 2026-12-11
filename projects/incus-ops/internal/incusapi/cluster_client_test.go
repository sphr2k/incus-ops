package incusapi

import (
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

type clusterRequest struct {
	server, method, path, target string
}

// clusterFixture is a three-member cluster: the endpoint is node-a, node-b
// answers at its own address, and the address of node-c answers as node-b.
type clusterFixture struct {
	t        *testing.T
	mu       sync.Mutex
	requests []clusterRequest
	records  map[string]map[string]any
	enrolled []manifest.MemberEnrollment
	config   Config
	// urls are the servers' addresses; server i answers as node-a, node-b
	// and again node-b.
	urls []string
}

func newClusterFixture(t *testing.T) *clusterFixture {
	t.Helper()
	f := &clusterFixture{t: t, records: make(map[string]map[string]any)}
	handler := func(server string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) { f.serve(server, w, r) }
	}
	cfg, urls := newTestMethodServers(t, http.MethodPost, handler("node-a"), handler("node-b"), handler("node-c"))
	for i, name := range []string{"node-a", "node-b", "node-c"} {
		id := uuid.New()
		f.enrolled = append(f.enrolled, manifest.MemberEnrollment{Name: name, ID: id})
		f.records[name] = map[string]any{"server_name": name, "url": urls[i], "status": "Online", "config": map[string]string{enrollmentKey: id.String()}}
	}
	f.config, f.urls = cfg, urls
	return f
}

func (f *clusterFixture) serve(server string, w http.ResponseWriter, r *http.Request) {
	target := r.URL.Query().Get("target")
	f.mu.Lock()
	f.requests = append(f.requests, clusterRequest{server, r.Method, r.URL.Path, target})
	f.mu.Unlock()
	if r.Method == http.MethodPost && r.URL.Path == "/1.0/instances" {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"type": "async", "status_code": 100, "operation": "/1.0/operations/44444444-4444-4444-8444-444444444444", "metadata": map[string]any{"id": "44444444-4444-4444-8444-444444444444"}})
		return
	}
	switch r.URL.Path {
	case "/1.0":
		member := server
		if server == "node-c" {
			member = "node-b"
		}
		reply(w, map[string]any{"auth": "trusted", "api_extensions": []string{"storage", "projects", "clustering"},
			"environment": map[string]any{"server_clustered": true, "server_name": member, "architectures": []string{server}}})
	case "/1.0/instances":
		reply(w, []map[string]string{{"name": "app-a", "location": "node-a"}, {"name": "app-b", "location": "node-b"}})
	case "/1.0/storage-pools/local/volumes/custom":
		reply(w, []map[string]string{{"name": "data", "type": "custom", "location": "node-a"}, {"name": "data", "type": "custom", "location": "node-b"}})
	default:
		name, found := strings.CutPrefix(r.URL.Path, "/1.0/cluster/members/")
		f.mu.Lock()
		record, known := f.records[name]
		if known {
			record = maps.Clone(record)
		}
		f.mu.Unlock()
		if !found || !known {
			replyError(w, http.StatusNotFound)
			return
		}
		reply(w, record)
	}
}

// set changes one field of a member record; an empty field removes the record.
func (f *clusterFixture) set(member, field string, value any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if field == "" {
		delete(f.records, member)
		return
	}
	f.records[member][field] = value
}

// sent returns the requests since the last call.
func (f *clusterFixture) sent() []clusterRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	requests := f.requests
	f.requests = nil
	return requests
}

func (f *clusterFixture) connect() *Cluster {
	f.t.Helper()
	cluster, err := ConnectCluster(f.t.Context(), f.config, f.enrolled)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(cluster.Close)
	f.sent()
	return cluster
}

func TestClusterWriterForMemberDispatchesToItsAddressWithItsTarget(t *testing.T) {
	f := newClusterFixture(t)
	cluster := f.connect()
	for _, member := range []string{"node-a", "node-b"} {
		writer, err := cluster.ForMember(t.Context(), member)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := writer.CreateInstance(t.Context(), api.InstancesPost{Source: api.InstanceSource{Type: "image"}}); err != nil {
			t.Fatalf("%s: %v", member, err)
		}
		var posts, lists []clusterRequest
		for _, request := range f.sent() {
			switch {
			case request.method == http.MethodPost:
				posts = append(posts, request)
			case request.path == "/1.0/instances":
				lists = append(lists, request)
			}
		}
		// The endpoint is node-a, so its own writes stay there.
		want := clusterRequest{member, http.MethodPost, "/1.0/instances", member}
		if len(posts) != 1 || posts[0] != want {
			t.Fatalf("%s: create sent as %v, want %v", member, posts, want)
		}
		if len(lists) != 1 || lists[0].server != "node-a" || lists[0].target != "" {
			t.Fatalf("%s: inventory read as %v, want the endpoint", member, lists)
		}
	}
}

func TestClusterInventoryIsProjectWideAndKeepsLocation(t *testing.T) {
	f := newClusterFixture(t)
	cluster := f.connect()
	instances, err := cluster.ListInstances(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(instances) != 2 || instances[0].Location != "node-a" || instances[1].Location != "node-b" {
		t.Fatalf("instances %v", instances)
	}
	volumes, err := cluster.ListCustomVolumes(t.Context(), "local")
	if err != nil || len(volumes) != 2 {
		t.Fatalf("volumes %v: %v", volumes, err)
	}
	for _, request := range f.sent() {
		if request.server != "node-a" || request.target != "" {
			t.Fatalf("inventory request %v did not use the endpoint", request)
		}
	}
	// A member writer sees its own entries; the others are not a violation.
	writer, err := cluster.ForMember(t.Context(), "node-b")
	if err != nil {
		t.Fatal(err)
	}
	own, err := writer.ListCustomVolumes(t.Context(), "local")
	if err != nil || len(own) != 1 || own[0].Location != "node-b" {
		t.Fatalf("member volumes %v: %v", own, err)
	}
	mine, err := writer.ListInstances(t.Context())
	if err != nil || len(mine) != 1 || mine[0].Name != "app-b" {
		t.Fatalf("member instances %v: %v", mine, err)
	}
}

func TestClusterRejectsMemberThatAnswersAsAnother(t *testing.T) {
	f := newClusterFixture(t)
	cluster := f.connect()
	if !errors.Is(cluster.MemberErr("node-c"), ErrClusterMember) {
		t.Fatalf("impostor at connect: %v", cluster.MemberErr("node-c"))
	}
	if _, err := cluster.ForMember(t.Context(), "node-c"); !errors.Is(err, ErrClusterMember) {
		t.Fatalf("impostor: %v", err)
	}
	for _, member := range []string{"node-a", "node-b"} {
		if err := cluster.MemberErr(member); err != nil {
			t.Fatalf("%s: %v", member, err)
		}
	}
	if !slices.Equal(cluster.Members(), []string{"node-a", "node-b", "node-c"}) {
		t.Fatalf("members %v", cluster.Members())
	}
}

func TestClusterRejectsReplacedMissingOfflineOrUnenrolledMember(t *testing.T) {
	for _, step := range []struct {
		name  string
		field string
		value any
		want  error
	}{
		{"replaced", "config", map[string]string{enrollmentKey: uuid.NewString()}, ErrClusterMember},
		{"offline", "status", "Offline", ErrMemberUnavailable},
		{"unreachable", "url", "https://127.0.0.1:1", ErrMemberUnavailable},
		{"missing", "", nil, ErrClusterMember},
		// node-a's server answers as node-a, not as node-b.
		{"moved to another member", "url", "", ErrClusterMember},
	} {
		t.Run(step.name, func(t *testing.T) {
			f := newClusterFixture(t)
			cluster := f.connect()
			if _, err := cluster.ForMember(t.Context(), "node-x"); !errors.Is(err, ErrClusterMember) {
				t.Fatalf("unenrolled: %v", err)
			}
			if _, err := cluster.ForMember(t.Context(), "node-b"); err != nil {
				t.Fatalf("node-b before the change: %v", err)
			}
			value := step.value
			if step.name == "moved to another member" {
				value = f.urls[0]
			}
			f.set("node-b", step.field, value)
			if _, err := cluster.ForMember(t.Context(), "node-b"); !errors.Is(err, step.want) {
				t.Fatalf("node-b: %v", err)
			}
			if !errors.Is(cluster.MemberErr("node-b"), step.want) {
				t.Fatalf("reported: %v", cluster.MemberErr("node-b"))
			}
			if _, err := cluster.ForMember(t.Context(), "node-a"); err != nil {
				t.Fatalf("node-a affected: %v", err)
			}
		})
	}
}

func TestClusterConnectsAMemberThatWasOfflineAtStart(t *testing.T) {
	f := newClusterFixture(t)
	f.set("node-b", "status", "Offline")
	cluster := f.connect()
	if !errors.Is(cluster.MemberErr("node-b"), ErrMemberUnavailable) {
		t.Fatalf("offline at connect: %v", cluster.MemberErr("node-b"))
	}
	f.set("node-b", "status", "Online")
	writer, err := cluster.ForMember(t.Context(), "node-b")
	if err != nil || writer.ServerName() != "node-b" || !slices.Equal(writer.architectures, []string{"node-b"}) {
		t.Fatalf("first connect: %v", err)
	}
}

func TestClusterReconnectsAMemberThatReturnsAtANewAddress(t *testing.T) {
	f := newClusterFixture(t)
	cluster := f.connect()
	before, err := cluster.ForMember(t.Context(), "node-b")
	if err != nil {
		t.Fatal(err)
	}
	f.set("node-b", "status", "Offline")
	if _, err := cluster.ForMember(t.Context(), "node-b"); !errors.Is(err, ErrMemberUnavailable) {
		t.Fatalf("offline: %v", err)
	}
	// node-b comes back at the third server's address, which answers as node-b.
	f.set("node-b", "url", f.urls[2])
	f.set("node-b", "status", "Online")
	after, err := cluster.ForMember(t.Context(), "node-b")
	if err != nil || after == before {
		t.Fatalf("reconnect: %v", err)
	}
	f.sent()
	if _, err := after.CreateInstance(t.Context(), api.InstancesPost{Name: "app-new", Source: api.InstanceSource{Type: "image"}}); err != nil {
		t.Fatal(err)
	}
	for _, request := range f.sent() {
		if request.method == http.MethodPost && (request.server != "node-c" || request.target != "node-b") {
			t.Fatalf("create sent as %v, want the new address with target node-b", request)
		}
	}
	// The writer held from before still works on its own connection.
	if _, err := before.ListInstances(t.Context()); err != nil {
		t.Fatalf("retired writer: %v", err)
	}
}

func TestClusterWriterRejectsANameTakenOnAnotherMemberBeforeDispatch(t *testing.T) {
	f := newClusterFixture(t)
	cluster := f.connect()
	writer, err := cluster.ForMember(t.Context(), "node-b")
	if err != nil {
		t.Fatal(err)
	}
	// app-a lives on node-a; instance names are project-wide.
	_, err = writer.CreateInstance(t.Context(), api.InstancesPost{Name: "app-a", Source: api.InstanceSource{Type: "image"}})
	if !errors.Is(err, ErrNotDispatched) || !errors.Is(err, ErrUnsafeMutation) {
		t.Fatalf("duplicate name: %v", err)
	}
	for _, request := range f.sent() {
		if request.method == http.MethodPost {
			t.Fatalf("duplicate create dispatched: %v", request)
		}
	}
}

func TestClusterForMemberFailsAfterClose(t *testing.T) {
	f := newClusterFixture(t)
	cluster := f.connect()
	cluster.Close()
	if _, err := cluster.ForMember(t.Context(), "node-b"); !errors.Is(err, ErrClusterClosed) {
		t.Fatalf("after close: %v", err)
	}
	for _, request := range f.sent() {
		if request.path == "/1.0/cluster/members/node-b" {
			t.Fatal("closed cluster reread a member record")
		}
	}
}
