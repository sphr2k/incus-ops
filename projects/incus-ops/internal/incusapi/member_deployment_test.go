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

// A second deployment scoped to another cluster member brings its own project
// and shares the pool the first deployment owns.
func TestMemberScopedDeploymentCreatesItsProjectAndSharesAnExistingPool(t *testing.T) {
	const member = "node-b"
	owner, other := uuid.New(), uuid.New()
	var created atomic.Bool
	var poolWrites atomic.Int32
	cfg := newTestMethodServer(t, http.MethodPost, func(w http.ResponseWriter, r *http.Request) {
		target := r.URL.Query().Get("target")
		// Projects are cluster-global and take no member target.
		if strings.HasPrefix(r.URL.Path, "/1.0/projects") {
			if target != "" {
				t.Errorf("%s %s used target %q", r.Method, r.URL.Path, target)
			}
		} else if r.Method != http.MethodGet && target != member {
			t.Errorf("write %s used target %q", r.URL.Path, target)
		}
		switch {
		case r.URL.Path == "/1.0":
			reply(w, map[string]any{"auth": "trusted", "api_extensions": []string{"storage", "projects"}, "environment": map[string]any{"server_clustered": true, "server_name": member}})
		case r.URL.Path == "/1.0/projects" && r.Method == http.MethodPost:
			var post api.ProjectsPost
			if err := json.NewDecoder(r.Body).Decode(&post); err != nil || post.Name != testProject || post.Config[projectOwnerKey] != owner.String() {
				t.Errorf("project create: %v %+v", err, post)
			}
			created.Store(true)
			reply(w, nil)
		case r.URL.Path == "/1.0/projects/"+testProject:
			if !created.Load() {
				replyError(w, http.StatusNotFound)
				return
			}
			reply(w, map[string]any{"name": testProject, "config": map[string]string{"features.storage.volumes": "true", projectOwnerKey: owner.String()}})
		case r.URL.Path == "/1.0/storage-pools/shared" && r.Method == http.MethodGet:
			reply(w, map[string]any{"name": "shared", "driver": "dir", "status": "Created", "locations": []string{"node-a", member},
				"config": map[string]string{poolOwnerKey: other.String(), poolBackingKey: "synthetic"}})
		case r.URL.Path == "/1.0/storage-pools/pending" && r.Method == http.MethodGet:
			reply(w, map[string]any{"name": "pending", "driver": "dir", "status": "Pending"})
		default:
			if r.Method != http.MethodGet {
				poolWrites.Add(1)
			}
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
	guard := func() error { return nil }
	desired := api.ProjectPut{Config: api.ConfigMap{"features.storage.volumes": "true"}}
	if got := writer.ObserveBootstrapProject(t.Context(), testProject, owner, desired, false); got.Action != "create" {
		t.Fatalf("plan for the missing project: %+v", got)
	}
	if err := writer.EnsureManagedProject(t.Context(), testProject, owner, desired, guard); err != nil || !created.Load() {
		t.Fatalf("member-scoped project create: %v, created %v", err, created.Load())
	}

	if _, err := writer.EnsureManagedPool(t.Context(), "shared", "dir", owner, true, nil, guard); err != nil {
		t.Fatalf("existing pool of another writer: %v", err)
	}
	if got := writer.ObserveBootstrapPool(t.Context(), "shared", "dir", owner, true, nil, false); got.Action != "unchanged" {
		t.Fatalf("existing pool observation: %+v", got)
	}
	if _, err := writer.EnsureManagedPool(t.Context(), "shared", "dir", owner, false, nil, guard); !errors.Is(err, ErrManagedPool) {
		t.Fatalf("pool of another writer taken as owned: %v", err)
	}
	if got := writer.ObserveBootstrapPool(t.Context(), "absent", "dir", owner, false, nil, false); got.Action != "blocked" {
		t.Fatalf("plan offers a pool create that a member-scoped apply refuses: %+v", got)
	}
	for _, name := range []string{"pending", "absent"} {
		if _, err := writer.EnsureManagedPool(t.Context(), name, "dir", owner, true, nil, guard); !errors.Is(err, ErrManagedPool) {
			t.Fatalf("existing pool %s accepted: %v", name, err)
		}
		if got := writer.ObserveBootstrapPool(t.Context(), name, "dir", owner, true, nil, false); got.Action != "blocked" {
			t.Fatalf("existing pool %s observation: %+v", name, got)
		}
	}
	if got := poolWrites.Load(); got != 0 {
		t.Fatalf("existing pools were written %d times", got)
	}
}
