package incusapi

import (
	"net/http"
	"strings"
	"testing"
)

func TestProveProjectInstanceAbsent(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		clustered, restricted bool
		status                int
		want                  bool
	}{
		{"standalone 404", false, false, http.StatusNotFound, true},
		{"cluster 404", true, false, http.StatusNotFound, true},
		{"present elsewhere", true, false, http.StatusOK, false},
		{"restricted 404", true, true, http.StatusNotFound, false},
		{"forbidden", false, false, http.StatusForbidden, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fingerprint := strings.Repeat("a", 64)
			cfg := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				// Only the connection probe of the scoped member is targeted.
				if r.URL.Query().Has("target") && r.URL.Path != "/1.0" {
					t.Errorf("absence lookup scoped to a member: %s", r.URL)
				}
				switch r.URL.Path {
				case "/1.0":
					reply(w, map[string]any{"auth": "trusted", "auth_user_method": "tls", "auth_user_name": fingerprint,
						"config": map[string]string{}, "environment": map[string]any{"server_clustered": tc.clustered, "server_name": "node-a"}})
				case "/1.0/certificates/" + fingerprint:
					reply(w, map[string]any{"fingerprint": fingerprint, "type": "client", "restricted": tc.restricted})
				case "/1.0/instances/fixture":
					if tc.restricted {
						t.Error("continued after restricted authority")
					}
					if tc.status == http.StatusOK {
						reply(w, map[string]string{"name": "fixture", "location": "node-b"})
						return
					}
					replyError(w, tc.status)
				default:
					t.Errorf("unexpected request: %s", r.URL)
					replyError(w, http.StatusNotFound)
				}
			})
			if tc.clustered {
				cfg.ClusterMember = "node-a"
			}
			client, err := Connect(t.Context(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			if got := client.ProveProjectInstanceAbsent(t.Context(), "fixture"); got != tc.want {
				t.Fatalf("got %t, want %t", got, tc.want)
			}
		})
	}
}
