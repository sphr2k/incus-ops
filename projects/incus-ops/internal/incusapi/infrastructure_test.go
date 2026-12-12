package incusapi

import (
	"net/http"
	"sync/atomic"
	"testing"
)

// OpenTofu provisions project, pools and networks. incus-ops reads them and
// never writes, whatever markers an earlier release left on them.
func TestInfrastructureIsVerifiedAndNeverWritten(t *testing.T) {
	var writes atomic.Int32
	cfg := newTestMethodServer(t, http.MethodPost, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writes.Add(1)
			replyError(w, http.StatusForbidden)
			return
		}
		switch r.URL.Path {
		case "/1.0":
			reply(w, map[string]any{"auth": "trusted", "api_extensions": []string{"storage", "projects"}})
		case "/1.0/projects/" + testProject:
			reply(w, map[string]any{"name": testProject, "config": map[string]string{
				"features.storage.volumes": "true", "user.incus-ops.project-owner": "earlier-release"}})
		case "/1.0/storage-pools/shared":
			reply(w, map[string]any{"name": "shared", "driver": "dir", "status": "Created",
				"config": map[string]string{"user.incus-ops.pool-owner": "someone"}})
		case "/1.0/storage-pools/pending":
			reply(w, map[string]any{"name": "pending", "driver": "dir", "status": "Pending"})
		default:
			replyError(w, http.StatusNotFound)
		}
	})
	client, err := Connect(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	writer, err := NewWriter(client)
	if err != nil {
		t.Fatal(err)
	}
	if !writer.ProjectExists(t.Context(), testProject) {
		t.Fatal("provisioned project not accepted")
	}
	if got := writer.ObserveBootstrapProject(t.Context(), testProject); got.Action != "unchanged" {
		t.Fatalf("provisioned project observation: %+v", got)
	}
	if got := writer.ObserveBootstrapPool(t.Context(), "shared"); got.Action != "unchanged" {
		t.Fatalf("provisioned pool observation: %+v", got)
	}
	for _, name := range []string{"pending", "absent"} {
		if got := writer.ObserveBootstrapPool(t.Context(), name); got.Action != "blocked" {
			t.Fatalf("pool %s observation: %+v", name, got)
		}
	}
	if got := writes.Load(); got != 0 {
		t.Fatalf("infrastructure was written %d times", got)
	}
}
