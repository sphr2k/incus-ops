package incusapi

import (
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func TestMemberScopedCheckRebuild(t *testing.T) {
	const member = "node-a"
	var foreign atomic.Bool
	var snapshots atomic.Bool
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
	if err := writer.CheckRebuild(t.Context(), "app"); err != nil {
		t.Fatalf("local rebuild preflight: %v", err)
	}
	snapshots.Store(true)
	if err := writer.CheckRebuild(t.Context(), "app"); !errors.Is(err, ErrRebuildSnapshots) {
		t.Fatalf("snapshots: %v", err)
	}
	snapshots.Store(false)
	foreign.Store(true)
	if err := writer.CheckRebuild(t.Context(), "app"); !errors.Is(err, ErrClusterMember) {
		t.Fatalf("foreign rebuild: %v", err)
	}
}
