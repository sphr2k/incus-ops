package incusapi

import (
	"errors"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"
)

func TestMemberCustomVolumeInventory(t *testing.T) {
	for _, tc := range []struct {
		name   string
		data   any
		status int
		want   bool
	}{
		{"local", []map[string]string{{"location": "node-a", "name": "data", "type": "custom"}}, 0, true},
		{"empty", []any{}, 0, true},
		{"null", nil, 0, false},
		{"offline", nil, http.StatusServiceUnavailable, false},
		{"foreign", []map[string]string{{"location": "node-b", "name": "data", "type": "custom"}}, 0, false},
		{"unknown", []map[string]string{{"name": "data", "type": "custom"}}, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := connectTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/1.0" {
					reply(w, map[string]any{"auth": "trusted", "api_extensions": []string{"storage"}, "environment": map[string]bool{"server_clustered": true}})
					return
				}
				if r.URL.Path != "/1.0/storage-pools/local/volumes/custom" || r.URL.Query().Get("target") != "node-a" || r.URL.Query().Get("recursion") != "1" {
					t.Errorf("unexpected request: %s", r.URL)
					replyError(w, 400)
					return
				}
				if tc.status != 0 {
					replyError(w, tc.status)
					return
				}
				reply(w, tc.data)
			})
			got, err := c.ListMemberCustomVolumes(t.Context(), "node-a", "local")
			if (err == nil) != tc.want || (got != nil) != tc.want {
				t.Fatalf("unexpected inventory result: %v", err)
			}
		})
	}
}

func TestGetMemberCustomVolume(t *testing.T) {
	for _, location := range []string{"node-a", "node-b", ""} {
		t.Run("location="+location, func(t *testing.T) {
			c := connectTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/1.0" {
					reply(w, map[string]any{"auth": "trusted", "api_extensions": []string{"storage"}, "environment": map[string]bool{"server_clustered": true}})
					return
				}
				if r.URL.Path != "/1.0/storage-pools/local/volumes/custom/data" || r.URL.Query().Get("target") != "node-a" {
					t.Errorf("unexpected request: %s", r.URL)
					replyError(w, http.StatusBadRequest)
					return
				}
				reply(w, map[string]string{"name": "data", "location": location, "type": "custom"})
			})
			volume, etag, err := c.GetMemberCustomVolume(t.Context(), "node-a", "local", "data")
			if location == "node-a" {
				if err != nil || volume == nil || etag != `"rev1"` {
					t.Fatalf("unexpected result: %v, %q, %v", volume, etag, err)
				}
			} else if err != ErrClusterMember || volume != nil || etag != "" {
				t.Fatalf("foreign or unknown volume returned: %v, %q, %v", volume, etag, err)
			}
		})
	}
}

func TestGetInstanceOnMember(t *testing.T) {
	for _, location := range []string{"node-a", "node-b", ""} {
		t.Run("location="+location, func(t *testing.T) {
			c := connectTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/1.0" {
					reply(w, map[string]any{"auth": "trusted", "environment": map[string]bool{"server_clustered": true}})
					return
				}
				if r.URL.Path != "/1.0/instances/app" || r.URL.Query().Has("target") {
					t.Errorf("expected project-wide name lookup, got %s", r.URL)
					replyError(w, http.StatusBadRequest)
					return
				}
				reply(w, map[string]string{"name": "app", "location": location})
			})
			instance, etag, err := c.GetInstanceOnMember(t.Context(), "node-a", "app")
			if location == "node-a" {
				if err != nil || instance == nil || etag != `"rev1"` {
					t.Fatalf("unexpected result: %v, %q, %v", instance, etag, err)
				}
			} else if err != ErrClusterMember || instance != nil || etag != "" {
				t.Fatalf("foreign or unknown instance returned: %v, %q, %v", instance, etag, err)
			}
		})
	}
}

func TestVerifyVolumeUpdateRequiresFreshRevision(t *testing.T) {
	for _, tc := range []struct {
		tag   string
		err   error
		allow bool
	}{
		{`"original"`, nil, true},
		{`"changed"`, nil, false},
		{"", nil, false},
		{`"original"`, ErrClusterMember, false},
	} {
		err := verifyMemberUpdate(`"original"`, func() (*api.StorageVolume, string, error) {
			return &api.StorageVolume{}, tc.tag, tc.err
		})
		if tc.allow && err != nil || !tc.allow && !errors.Is(err, ErrNotDispatched) {
			t.Fatalf("unexpected result for %q: %v", tc.tag, err)
		}
	}
}

func TestVerifyMemberEnrollment(t *testing.T) {
	id := uuid.New()
	for _, tc := range []struct {
		name, status, marker string
		want                 bool
	}{
		{"matching", "Online", id.String(), true},
		{"replaced", "Online", uuid.NewString(), false},
		{"offline", "Offline", id.String(), false},
		{"unmarked", "Online", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := connectTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/1.0":
					reply(w, map[string]any{"auth": "trusted", "api_extensions": []string{"clustering"}, "environment": map[string]bool{"server_clustered": true}})
				case "/1.0/cluster/members/node-a":
					reply(w, map[string]any{"server_name": "node-a", "status": tc.status, "config": map[string]string{"user.incus-ops.enrollment": tc.marker}})
				default:
					t.Errorf("unexpected request: %s", r.URL)
					replyError(w, http.StatusNotFound)
				}
			})
			member, err := c.VerifyMemberEnrollment(t.Context(), "node-a", id)
			if (err == nil) != tc.want || (member != nil) != tc.want {
				t.Fatalf("unexpected result: %v", err)
			}
		})
	}
}

func TestEnrolledVolumeInventoryDiscardsEmptyResultAfterReplacement(t *testing.T) {
	id := uuid.New()
	replacement := uuid.New()
	var listed atomic.Bool
	c := connectTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/1.0":
			reply(w, map[string]any{"auth": "trusted", "api_extensions": []string{"clustering", "storage"}, "environment": map[string]bool{"server_clustered": true}})
		case "/1.0/cluster/members/node-a":
			marker := id
			if listed.Load() {
				marker = replacement
			}
			reply(w, map[string]any{"server_name": "node-a", "status": "Online", "config": map[string]string{"user.incus-ops.enrollment": marker.String()}})
		case "/1.0/storage-pools/local/volumes/custom":
			listed.Store(true)
			reply(w, []any{})
		default:
			t.Errorf("unexpected request: %s", r.URL)
			replyError(w, http.StatusNotFound)
		}
	})
	volumes, err := c.ListEnrolledMemberCustomVolumes(t.Context(), "node-a", id, "local")
	if !listed.Load() || volumes != nil || !errors.Is(err, ErrClusterMember) {
		t.Fatalf("replacement inventory accepted: %v, %v", volumes, err)
	}
}

func TestEnrolledInstanceLookupRejectsReplacement(t *testing.T) {
	id, replacement := uuid.New(), uuid.New()
	for _, status := range []int{http.StatusOK, http.StatusNotFound} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var lookedUp atomic.Bool
			c := connectTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/1.0":
					reply(w, map[string]any{"auth": "trusted", "api_extensions": []string{"clustering"}, "environment": map[string]bool{"server_clustered": true}})
				case "/1.0/cluster/members/node-a":
					marker := id
					if lookedUp.Load() {
						marker = replacement
					}
					reply(w, map[string]any{"server_name": "node-a", "status": "Online", "config": map[string]string{"user.incus-ops.enrollment": marker.String()}})
				case "/1.0/instances/app":
					lookedUp.Store(true)
					if status == http.StatusNotFound {
						replyError(w, status)
						return
					}
					reply(w, map[string]string{"name": "app", "location": "node-a"})
				default:
					t.Errorf("unexpected request: %s", r.URL)
					replyError(w, http.StatusNotFound)
				}
			})
			instance, etag, err := c.GetEnrolledMemberInstance(t.Context(), "node-a", id, "app")
			if !lookedUp.Load() || instance != nil || etag != "" || !errors.Is(err, ErrClusterMember) {
				t.Fatalf("replacement lookup returned %v, %q, %v", instance, etag, err)
			}
		})
	}
}
