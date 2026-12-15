package incusapi

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

// workerCluster is a two-member cluster (node-a is the pinned endpoint)
// whose node-b runs image workers: it creates instances, accepts staging
// directories, "runs" a started worker by publishing its result files at
// once, deletes stopped instances and accepts image uploads. Every request
// is logged with the server that received it.
type workerCluster struct {
	t          *testing.T
	mu         sync.Mutex
	urls       map[string]string
	enrolled   []manifest.MemberEnrollment
	instances  map[string]*api.Instance
	files      map[string]map[string][]byte
	operations string
	poolStatus string
	poolErrors int
	// volumes are the custom volumes of pool local on every member.
	volumes  []api.StorageVolume
	requests []clusterRequest
	config   Config
}

const workerImage = "1111111111111111111111111111111111111111111111111111111111111111"
const workerIdentity = "2222222222222222222222222222222222222222222222222222222222222222"

func newWorkerCluster(t *testing.T) *workerCluster {
	t.Helper()
	f := &workerCluster{t: t, urls: make(map[string]string), instances: make(map[string]*api.Instance),
		files: make(map[string]map[string][]byte), operations: "{}", poolStatus: "Created"}
	certPEM, keyPEM := newTestIdentity(t)
	clientCAs := x509.NewCertPool()
	clientCAs.AppendCertsFromPEM(certPEM)
	var shared []tls.Certificate
	var pin []byte
	for _, name := range []string{"node-a", "node-b"} {
		server := httptest.NewUnstartedServer(f.serve(name))
		server.TLS = &tls.Config{ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: clientCAs, Certificates: shared}
		server.StartTLS()
		t.Cleanup(server.Close)
		shared, pin = server.TLS.Certificates, server.Certificate().Raw
		f.urls[name] = server.URL
		f.enrolled = append(f.enrolled, manifest.MemberEnrollment{Name: name, ID: uuid.New()})
	}
	f.config = Config{Endpoint: f.urls["node-a"], Project: testProject,
		ServerCertPEM: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: pin})),
		ClientCertPEM: string(certPEM), ClientKeyPEM: string(keyPEM)}
	return f
}

func (f *workerCluster) sent(keep func(clusterRequest) bool) []clusterRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []clusterRequest
	for _, request := range f.requests {
		if keep(request) {
			out = append(out, request)
		}
	}
	return out
}

func (f *workerCluster) accept(w http.ResponseWriter) {
	id := uuid.NewString()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(map[string]any{"type": "async", "status_code": 100, "operation": "/1.0/operations/" + id,
		"metadata": api.Operation{ID: id, StatusCode: api.Running, Status: "Running"}})
}

func (f *workerCluster) file(w http.ResponseWriter, kind string, uid int, data []byte) {
	w.Header().Set("X-Incus-uid", fmt.Sprint(uid))
	w.Header().Set("X-Incus-gid", fmt.Sprint(uid))
	w.Header().Set("X-Incus-type", kind)
	if kind == "directory" {
		w.Header().Set("X-Incus-mode", "0700")
		reply(w, []string{})
		return
	}
	w.Header().Set("X-Incus-mode", "0600")
	_, _ = w.Write(data)
}

func (f *workerCluster) serve(server string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		target := r.URL.Query().Get("target")
		f.mu.Lock()
		defer f.mu.Unlock()
		f.requests = append(f.requests, clusterRequest{server, r.Method, r.URL.Path, target})
		path := r.URL.Path
		switch {
		case path == "/1.0":
			reply(w, map[string]any{"auth": "trusted", "auth_user_method": "tls", "auth_user_name": workerIdentity, "config": map[string]string{},
				"api_extensions": []string{"storage", "projects", "clustering", "instances", "network", "directory_manipulation"},
				"environment":    map[string]any{"server_clustered": true, "server_name": server, "architectures": []string{"x86_64"}}})
		case path == "/1.0/certificates/"+workerIdentity:
			reply(w, map[string]any{"type": "client", "fingerprint": workerIdentity, "restricted": false})
		case strings.HasPrefix(path, "/1.0/cluster/members/"):
			name := strings.TrimPrefix(path, "/1.0/cluster/members/")
			for _, member := range f.enrolled {
				if member.Name == name {
					reply(w, map[string]any{"server_name": name, "url": f.urls[name], "status": "Online",
						"config": map[string]string{enrollmentKey: member.ID.String()}})
					return
				}
			}
			replyError(w, http.StatusNotFound)
		case path == "/1.0/operations" && r.Method == http.MethodGet:
			reply(w, json.RawMessage(f.operations))
		case strings.HasPrefix(path, "/1.0/operations/"):
			reply(w, api.Operation{ID: strings.TrimPrefix(path, "/1.0/operations/"), StatusCode: api.Success, Status: "Success"})
		case path == "/1.0/projects/"+testProject:
			reply(w, map[string]any{"name": testProject, "config": map[string]string{"features.storage.volumes": "true", "features.images": "true"}})
		case path == "/1.0/storage-pools/local" && r.Method == http.MethodGet:
			if f.poolErrors > 0 {
				f.poolErrors--
				replyError(w, http.StatusServiceUnavailable)
				return
			}
			reply(w, map[string]any{"name": "local", "driver": "dir", "status": f.poolStatus, "locations": []string{"node-a", "node-b"}})
		case path == "/1.0/storage-pools/local/volumes/custom":
			volumes := append([]api.StorageVolume{}, f.volumes...)
			reply(w, volumes)
		case path == "/1.0/images/"+workerImage:
			reply(w, map[string]any{"fingerprint": workerImage, "type": "container", "architecture": "x86_64", "properties": map[string]string{"type": "oci"}})
		case path == "/1.0/images" && r.Method == http.MethodPost:
			_, _ = io.Copy(io.Discard, r.Body)
			f.accept(w)
		case path == "/1.0/networks/egress":
			reply(w, map[string]any{"name": "egress", "managed": true, "type": "bridge"})
		case path == "/1.0/instances" && r.Method == http.MethodGet:
			instances := make([]*api.Instance, 0, len(f.instances))
			for _, instance := range f.instances {
				instances = append(instances, instance)
			}
			reply(w, instances)
		case path == "/1.0/instances" && r.Method == http.MethodPost:
			var payload api.InstancesPost
			_ = json.NewDecoder(r.Body).Decode(&payload)
			config := maps.Clone(payload.Config)
			config["volatile.base_image"], config["image.type"] = payload.Source.Fingerprint, "oci"
			put := payload.InstancePut
			put.Config = config
			f.instances[payload.Name] = &api.Instance{InstancePut: put, Name: payload.Name, Project: testProject, Type: string(payload.Type),
				StatusCode: api.Stopped, Status: "Stopped", Location: target, ExpandedConfig: maps.Clone(config), ExpandedDevices: payload.Devices}
			f.files[payload.Name] = make(map[string][]byte)
			f.accept(w)
		default:
			name, rest, _ := strings.Cut(strings.TrimPrefix(path, "/1.0/instances/"), "/")
			instance := f.instances[name]
			if !strings.HasPrefix(path, "/1.0/instances/") || instance == nil {
				replyError(w, http.StatusNotFound)
				return
			}
			switch {
			case rest == "" && r.Method == http.MethodGet:
				reply(w, instance)
			case rest == "" && r.Method == http.MethodDelete:
				delete(f.instances, name)
				f.accept(w)
			case rest == "state" && r.Method == http.MethodPut:
				// The worker runs to completion at once and publishes its
				// result as its unprivileged user.
				f.files[name][diskWorkerStage+"/result/metadata.tar.gz"] = []byte("metadata")
				f.files[name][diskWorkerStage+"/result/rootfs.img"] = []byte("rootfs")
				f.accept(w)
			case rest == "files" && r.Method == http.MethodGet:
				file := r.URL.Query().Get("path")
				data, found := f.files[name][file]
				switch {
				case file == diskWorkerStage && found:
					f.file(w, "directory", diskWorkerUID, nil)
				case found:
					f.file(w, "file", diskWorkerUID, data)
				default:
					replyError(w, http.StatusNotFound)
				}
			case rest == "files" && r.Method == http.MethodPost:
				f.files[name][r.URL.Query().Get("path")] = nil
				reply(w, nil)
			default:
				replyError(w, http.StatusNotFound)
			}
		}
	}
}

func TestClusterMemberWriterRunsDiskWorkerAndImportOnItsOwnMember(t *testing.T) {
	f := newWorkerCluster(t)
	cluster, err := ConnectCluster(t.Context(), f.config, f.enrolled)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cluster.Close)
	writer, err := cluster.ForMember(t.Context(), "node-b")
	if err != nil {
		t.Fatal(err)
	}
	cfg := DiskWorkerConfig{Fingerprint: workerImage, Pool: "local", Network: "egress", Origins: []string{"https://images.example"}}
	image := manifest.ImageSpec{Architecture: "x86_64", Source: manifest.ImageSourceSpec{Disk: &manifest.DiskImageSource{
		URL: "https://images.example/disk.img", Format: "raw", Compression: "none", SHA256: strings.Repeat("3", 64)}}}
	owner := uuid.New()
	dir, release, err := writer.PrepareDiskWorker(t.Context(), cfg, owner, image, func(context.Context) error { return nil })
	if err != nil {
		t.Fatalf("disk worker on a member: %v", err)
	}
	for _, file := range []string{"metadata.tar.gz", "rootfs.img"} {
		if _, err := os.Stat(filepath.Join(dir, file)); err != nil {
			t.Fatalf("worker result %s not staged: %v", file, err)
		}
	}
	metadata, _ := os.Open(filepath.Join(dir, "metadata.tar.gz"))
	root, _ := os.Open(filepath.Join(dir, "rootfs.img"))
	if _, err := writer.SubmitDiskImage(t.Context(), metadata, root); err != nil {
		t.Fatalf("image import on a member: %v", err)
	}
	_ = metadata.Close()
	_ = root.Close()
	release()

	f.mu.Lock()
	remaining := len(f.instances)
	f.mu.Unlock()
	if remaining != 0 {
		t.Fatal("finished worker was not removed")
	}
	// Every write of the worker and the import reached node-b's own address
	// with node-b as target; only the project-wide name check of the create
	// read the endpoint's inventory.
	writes := f.sent(func(r clusterRequest) bool { return r.method != http.MethodGet })
	if len(writes) < 5 {
		t.Fatalf("worker writes missing: %v", writes)
	}
	for _, request := range writes {
		if request.server != "node-b" || request.target != "node-b" {
			t.Fatalf("worker write %v did not go to the member", request)
		}
	}
	for _, request := range f.sent(func(r clusterRequest) bool { return strings.HasPrefix(r.path, "/1.0/instances/") }) {
		if request.server != "node-b" || request.target != "node-b" {
			t.Fatalf("worker read %v did not go to the member", request)
		}
	}
	// The worker is named for its member, so the same import on another
	// member cannot collide with it project-wide.
	other, err := cluster.ForMember(t.Context(), "node-a")
	if err != nil {
		t.Fatal(err)
	}
	nameB, _, _ := writer.diskWorkerPlan(cfg, owner, image)
	nameA, _, _ := other.diskWorkerPlan(cfg, owner, image)
	if nameA == nameB {
		t.Fatal("workers of two members share a project-wide name")
	}
}

func TestMemberClientDecidesInventoryAuthorityAtTheClusterEndpoint(t *testing.T) {
	f := newWorkerCluster(t)
	cfg := f.config
	cfg.ClusterMember = "node-b"
	client, err := Connect(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	if !client.AuthoritativeInventory(t.Context()) || !client.NoActiveProjectOperations(t.Context()) {
		t.Fatal("member client on a cluster has no authoritative idle inventory")
	}
	lists := f.sent(func(r clusterRequest) bool { return r.path == "/1.0/operations" })
	if len(lists) != 1 || lists[0].server != "node-a" || lists[0].target != "" {
		t.Fatalf("operation index not read project-wide at the endpoint: %v", lists)
	}
	f.mu.Lock()
	f.operations = `{"running":[{"id":"00000000-0000-4000-8000-000000000001","status_code":103,"location":"node-a"}]}`
	f.mu.Unlock()
	if client.NoActiveProjectOperations(t.Context()) {
		t.Fatal("running operation of another member treated as idle")
	}
}

func TestMemberInventoryCheckDefersReadFailuresAndRejectsMismatches(t *testing.T) {
	f := newWorkerCluster(t)
	cluster, err := ConnectCluster(t.Context(), f.config, f.enrolled)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cluster.Close)
	writer, err := cluster.ForMember(t.Context(), "node-b")
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.poolErrors = 1
	f.mu.Unlock()
	if err := writer.CheckMemberInventory(t.Context(), []string{"local"}); !errors.Is(err, ErrMemberUnavailable) || errors.Is(err, ErrClusterMember) {
		t.Fatalf("failed pool read: %v", err)
	}
	if err := writer.CheckMemberInventory(t.Context(), []string{"local"}); err != nil {
		t.Fatalf("check after the failure passed: %v", err)
	}
	f.mu.Lock()
	f.poolStatus = "Pending"
	f.mu.Unlock()
	if err := writer.CheckMemberInventory(t.Context(), []string{"local"}); !errors.Is(err, ErrMemberUnavailable) || errors.Is(err, ErrClusterMember) {
		t.Fatalf("pool not created yet: %v", err)
	}
	if err := writer.CheckMemberInventory(t.Context(), []string{"missing"}); !errors.Is(err, ErrClusterMember) {
		t.Fatalf("missing pool: %v", err)
	}
}

// The successor's startup check reads the project-wide inventory like the
// cluster-mode runtime it predicts: another member's instances and volumes,
// such as that member's broker, belong to it and do not fail the check.
func TestMemberStartupCheckAcceptsOtherMembersInventory(t *testing.T) {
	f := newWorkerCluster(t)
	f.instances["ops-broker-node-b"] = &api.Instance{Name: "ops-broker-node-b", Project: testProject, Type: "container",
		Status: "Stopped", StatusCode: api.Stopped, Location: "node-b"}
	f.volumes = []api.StorageVolume{{Name: "ops-broker-state", Type: "custom", ContentType: "filesystem", Location: "node-b"}}
	cluster, err := ConnectCluster(t.Context(), f.config, f.enrolled)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cluster.Close)
	writer, err := cluster.ForMember(t.Context(), "node-a")
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.CheckMemberInventory(t.Context(), []string{"local"}); err != nil {
		t.Fatalf("the runtime's own check fails: %v", err)
	}
	if err := writer.CheckMemberStartup(t.Context(), "node-a", []string{"local"}); err != nil {
		t.Fatalf("the startup check refuses another member's inventory: %v", err)
	}
	// An entry without a member location is still a scope violation.
	f.mu.Lock()
	f.volumes = append(f.volumes, api.StorageVolume{Name: "orphan", Type: "custom", ContentType: "filesystem"})
	f.mu.Unlock()
	if err := writer.CheckMemberStartup(t.Context(), "node-a", []string{"local"}); !errors.Is(err, ErrClusterMember) {
		t.Fatalf("an unlocated volume passed: %v", err)
	}
}

func TestMemberClientCollectsItsUnreferencedFileProjection(t *testing.T) {
	owner := uuid.New()
	digest := strings.Repeat("a", 64)
	fingerprint := strings.Repeat("b", 64)
	candidate := api.StorageVolume{
		Name: fileProjectionName(owner, digest), Type: "custom", ContentType: "filesystem", Location: "node-b",
		CreatedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), UsedBy: []string{},
		StorageVolumePut: api.StorageVolumePut{Config: map[string]string{
			fileOwnerKey: owner.String(), fileDigestKey: digest, "security.shifted": "true",
		}},
	}
	path := "/1.0/storage-pools/fixture/volumes/custom"
	var urls []string
	var mu sync.Mutex
	var deletes []clusterRequest
	handler := func(server string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("ETag", "\"fixture\"")
			switch strings.TrimSuffix(r.URL.Path, "/") {
			case "/1.0":
				reply(w, map[string]any{"auth": "trusted", "auth_user_method": "tls", "auth_user_name": fingerprint, "config": map[string]string{},
					"api_extensions": []string{"projects", "storage", "clustering"},
					"environment":    map[string]any{"server_clustered": true, "server_name": server}})
			case "/1.0/cluster/members/node-b":
				reply(w, map[string]any{"server_name": "node-b", "url": urls[1], "status": "Online"})
			case "/1.0/certificates/" + fingerprint:
				reply(w, map[string]any{"fingerprint": fingerprint, "type": api.CertificateTypeClient})
			case "/1.0/projects/" + testProject:
				reply(w, map[string]any{"name": testProject, "config": map[string]string{"features.storage.volumes": "true"}})
			case path:
				reply(w, []api.StorageVolume{candidate})
			case path + "/" + candidate.Name + "/snapshots":
				reply(w, []api.StorageVolumeSnapshot{})
			case path + "/" + candidate.Name:
				if r.Method == http.MethodDelete {
					mu.Lock()
					deletes = append(deletes, clusterRequest{server, r.Method, r.URL.Path, r.URL.Query().Get("target")})
					mu.Unlock()
					reply(w, nil)
					return
				}
				reply(w, candidate)
			default:
				t.Errorf("unexpected native request %s %s", r.Method, r.URL.Path)
				replyError(w, http.StatusNotFound)
			}
		}
	}
	cfg, servers := newTestMethodServers(t, http.MethodDelete, handler("node-a"), handler("node-b"))
	urls = servers
	cfg.ClusterMember = "node-b"
	client, err := Connect(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	writer, err := NewWriter(client)
	if err != nil {
		t.Fatal(err)
	}
	result, err := writer.CollectFileProjections(t.Context(), "fixture", owner, nil, func(remove func() error) error { return remove() })
	if err != nil || result.Collected != 1 {
		t.Fatalf("member client did not collect its projection: %+v, %v", result, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(deletes) != 1 || deletes[0].server != "node-b" || deletes[0].target != "node-b" {
		t.Fatalf("projection delete sent as %v", deletes)
	}
}
