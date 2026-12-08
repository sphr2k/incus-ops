package incusapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"
)

func TestMemberScopedWriter(t *testing.T) {
	const member = "node-a"
	var foreign atomic.Bool
	var dispatches atomic.Int32
	cfg := newTestMethodServer(t, http.MethodPost, func(w http.ResponseWriter, r *http.Request) {
		target := r.URL.Query().Get("target")
		if r.Method == http.MethodPost {
			dispatches.Add(1)
			if target != member {
				t.Errorf("write used target %q", target)
			}
			if r.URL.Path == "/1.0/instances" {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"type": "async", "status_code": 100, "operation": "/1.0/operations/44444444-4444-4444-8444-444444444444", "metadata": map[string]any{"id": "44444444-4444-4444-8444-444444444444"}})
				return
			}
			reply(w, nil)
			return
		}
		location := member
		if foreign.Load() {
			location = "node-b"
		}
		switch r.URL.Path {
		case "/1.0":
			reply(w, map[string]any{"auth": "trusted", "api_extensions": []string{"storage", "projects"}, "environment": map[string]any{"server_clustered": true, "server_name": member}})
		case "/1.0/projects/lab":
			reply(w, map[string]any{"name": "lab", "config": map[string]string{"features.storage.volumes": "true"}})
		case "/1.0/instances":
			if target != "" {
				t.Error("inventory must see foreign instances")
			}
			reply(w, []map[string]string{{"name": "app", "location": location}})
		case "/1.0/instances/app":
			reply(w, map[string]string{"name": "app", "location": location})
		case "/1.0/storage-pools/local":
			reply(w, map[string]any{"name": "local", "driver": "dir", "status": "Created", "locations": []string{member, "node-b"}})
		case "/1.0/storage-pools/local/volumes/custom":
			if target != "" {
				t.Error("inventory must see foreign volumes")
			}
			reply(w, []map[string]string{{"name": "data", "location": location}})
		default:
			replyError(w, http.StatusNotFound)
		}
	})
	plain, err := Connect(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(plain.Close)
	if _, err := NewWriter(plain); !errors.Is(err, ErrUnsafeMutation) {
		t.Fatalf("untargeted writer: %v", err)
	}
	cfg.ClusterMember = "node-b"
	if _, err := Connect(t.Context(), cfg); !errors.Is(err, ErrClusterMember) {
		t.Fatalf("wrong endpoint member: %v", err)
	}
	cfg.ClusterMember = member
	client, err := Connect(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	writer, err := NewWriter(client)
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.CheckMemberInventory(t.Context(), []string{"local"}); err != nil {
		t.Fatal(err)
	}
	instance := api.InstancesPost{Source: api.InstanceSource{Type: "image"}}
	if _, err := writer.CreateInstance(t.Context(), instance); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.CreateVolume(t.Context(), "local", api.StorageVolumesPost{Type: "custom"}); err != nil {
		t.Fatal(err)
	}
	foreign.Store(true)
	if _, err := writer.CreateInstance(t.Context(), instance); !errors.Is(err, ErrClusterMember) {
		t.Fatalf("foreign create: %v", err)
	}
	if _, err := writer.CreateVolume(t.Context(), "local", api.StorageVolumesPost{Type: "custom"}); !errors.Is(err, ErrClusterMember) {
		t.Fatalf("foreign volume create: %v", err)
	}
	if _, err := writer.ChangePower(t.Context(), "app", "start"); !errors.Is(err, ErrClusterMember) {
		t.Fatalf("foreign power: %v", err)
	}
	if err := writer.EnsureManagedProject(t.Context(), "lab", uuid.New(), api.ProjectPut{}, func() error { t.Error("global project dispatch"); return nil }); err == nil {
		t.Fatal("project drift accepted")
	}
	if got := dispatches.Load(); got != 2 {
		t.Fatalf("issued %d mutations, want 2", got)
	}
}
