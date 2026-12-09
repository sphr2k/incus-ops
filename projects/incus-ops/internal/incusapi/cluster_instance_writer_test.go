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

func TestClusterInstanceCreateTargetsEnrolledMember(t *testing.T) {
	id := uuid.New()
	fingerprint := strings.Repeat("a", 64)
	var duplicate atomic.Bool
	var posts atomic.Int32
	config := newTestMethodServer(t, http.MethodPost, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/1.0":
			reply(w, map[string]any{"auth": "trusted", "api_extensions": []string{"projects", "clustering"}, "environment": map[string]bool{"server_clustered": true}})
		case "/1.0/projects/lab":
			reply(w, map[string]any{"name": "lab", "config": map[string]string{"features.images": "true"}})
		case "/1.0/images/" + fingerprint:
			reply(w, map[string]string{"fingerprint": fingerprint, "architecture": "x86_64", "type": "container"})
		case "/1.0/cluster/members/node-a":
			reply(w, map[string]any{"server_name": "node-a", "status": "Online", "architecture": "x86_64", "config": map[string]string{"user.incus-ops.enrollment": id.String()}})
		case "/1.0/instances":
			if r.Method == http.MethodGet {
				if r.URL.Query().Has("target") {
					t.Error("instance inventory must be project-wide")
				}
				if duplicate.Load() {
					reply(w, []map[string]string{{"name": "app", "location": "node-b"}})
					return
				}
				reply(w, []any{})
				return
			}
			posts.Add(1)
			var post api.InstancesPost
			if err := json.NewDecoder(r.Body).Decode(&post); err != nil || r.URL.Query().Get("target") != "node-a" || post.Source.Server != "" || post.Source.Fingerprint != fingerprint {
				t.Errorf("unexpected dispatch: %v", err)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"type": "async", "status_code": 100, "operation": "/1.0/operations/" + id.String(), "metadata": map[string]string{"id": id.String()}})
		default:
			t.Errorf("unexpected request: %s", r.URL)
			replyError(w, http.StatusNotFound)
		}
	})
	ctx := t.Context()
	c, err := Connect(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	writer, err := NewClusterInstanceWriter(c)
	if err != nil {
		t.Fatal(err)
	}
	post := api.InstancesPost{Name: "app", Type: api.InstanceTypeContainer, InstancePut: api.InstancePut{Architecture: "x86_64"}, Source: api.InstanceSource{Type: "image", Fingerprint: fingerprint, Server: "https://unused.invalid"}}
	if _, err := writer.Create(ctx, "node-a", uuid.New(), post); !errors.Is(err, ErrNotDispatched) {
		t.Fatalf("wrong enrollment: %v", err)
	}
	if op, err := writer.Create(ctx, "node-a", id, post); err != nil || op != id {
		t.Fatalf("create: %v, %v", op, err)
	}
	duplicate.Store(true)
	if _, err := writer.Create(ctx, "node-a", id, post); !errors.Is(err, ErrNotDispatched) {
		t.Fatalf("foreign duplicate: %v", err)
	}
	if n := posts.Load(); n != 1 {
		t.Fatalf("sent %d create requests, want 1", n)
	}
}

func TestClusterPowerChecksIncarnation(t *testing.T) {
	id, incarnation := uuid.New(), uuid.New()
	var puts atomic.Int32
	config := newTestMethodServer(t, http.MethodPut, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/1.0":
			reply(w, map[string]any{"auth": "trusted", "api_extensions": []string{"clustering"}, "environment": map[string]bool{"server_clustered": true}})
		case "/1.0/cluster/members/node-a":
			reply(w, map[string]any{"server_name": "node-a", "status": "Online", "config": map[string]string{"user.incus-ops.enrollment": id.String()}})
		case "/1.0/instances/app":
			reply(w, map[string]any{"name": "app", "location": "node-a", "config": map[string]string{"volatile.uuid": incarnation.String()}})
		case "/1.0/instances/app/state":
			puts.Add(1)
			var put api.InstanceStatePut
			if err := json.NewDecoder(r.Body).Decode(&put); err != nil || r.Method != http.MethodPut || r.URL.Query().Get("target") != "node-a" || put.Action != "start" {
				t.Errorf("unexpected power request: %v", err)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"type": "async", "status_code": 100, "operation": "/1.0/operations/" + id.String(), "metadata": map[string]string{"id": id.String()}})
		default:
			t.Errorf("unexpected request: %s", r.URL)
			replyError(w, http.StatusNotFound)
		}
	})
	ctx := t.Context()
	c, err := Connect(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	writer, err := NewClusterInstanceWriter(c)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.ChangePower(ctx, "node-a", id, "app", uuid.New(), "start"); !errors.Is(err, ErrNotDispatched) {
		t.Fatalf("replacement instance: %v", err)
	}
	if op, err := writer.ChangePower(ctx, "node-a", id, "app", incarnation, "start"); err != nil || op != id {
		t.Fatalf("start: %v, %v", op, err)
	}
	if n := puts.Load(); n != 1 {
		t.Fatalf("sent %d power requests, want 1", n)
	}
}
