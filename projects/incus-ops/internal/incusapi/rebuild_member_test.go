package incusapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"
)

func TestMemberScopedRebuildChecksAndDispatch(t *testing.T) {
	const member = "node-a"
	var foreign atomic.Bool
	var snapshots atomic.Bool
	var rebuilds atomic.Int32
	fingerprint := strings.Repeat("a", 64)
	operation := uuid.New()
	cfg := newTestMethodServer(t, http.MethodPost, func(w http.ResponseWriter, r *http.Request) {
		target := r.URL.Query().Get("target")
		location := member
		if foreign.Load() {
			location = "node-b"
		}
		switch {
		case r.URL.Path == "/1.0":
			reply(w, map[string]any{
				"auth": "trusted",
				"api_extensions": []string{
					"storage", "projects", "instances_rebuild",
				},
				"environment": map[string]any{"server_clustered": true, "server_name": member},
			})
		case r.URL.Path == "/1.0/instances":
			if target != "" {
				t.Error("inventory must see foreign instances")
			}
			reply(w, []map[string]string{{"name": "app", "location": location}})
		case r.URL.Path == "/1.0/instances/app":
			reply(w, map[string]string{"name": "app", "location": location})
		case r.URL.Path == "/1.0/images/"+fingerprint:
			if target != member {
				t.Errorf("image lookup used target %q", target)
			}
			reply(w, api.Image{Fingerprint: fingerprint, Architecture: "x86_64", Type: "container",
				ImagePut: api.ImagePut{Properties: map[string]string{"type": "oci"}}})
		case r.URL.Path == "/1.0/instances/app/rebuild":
			rebuilds.Add(1)
			var payload api.InstanceRebuildPost
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || r.Method != http.MethodPost ||
				target != member || payload.Source.Fingerprint != fingerprint {
				t.Errorf("rebuild request method=%s target=%q source=%+v error=%v", r.Method, target, payload.Source, err)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"type": "async", "status_code": 100,
				"operation": "/1.0/operations/" + operation.String(), "metadata": api.Operation{ID: operation.String()}})
		case strings.HasSuffix(r.URL.Path, "/snapshots"):
			if target != member {
				t.Errorf("snapshot inventory used target %q", target)
			}
			if snapshots.Load() {
				reply(w, []string{"/1.0/instances/app/snapshots/keep"})
				return
			}
			reply(w, []string{})
		default:
			replyError(w, http.StatusNotFound)
		}
	})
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
	if got, err := writer.RebuildInstance(t.Context(), "app", fingerprint, "x86_64"); err != nil || got != operation {
		t.Fatalf("local rebuild: %s, %v", got, err)
	}
	snapshots.Store(true)
	if _, err := writer.RebuildInstance(t.Context(), "app", fingerprint, "x86_64"); !errors.Is(err, ErrRebuildSnapshots) {
		t.Fatalf("snapshots: %v", err)
	}
	snapshots.Store(false)
	foreign.Store(true)
	if _, err := writer.RebuildInstance(t.Context(), "app", fingerprint, "x86_64"); !errors.Is(err, ErrClusterMember) {
		t.Fatalf("foreign rebuild: %v", err)
	}
	if got := rebuilds.Load(); got != 1 {
		t.Fatalf("native rebuild requests = %d, want one local request", got)
	}
}
