package incusapi

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func TestNoActiveProjectOperations(t *testing.T) {
	fingerprint := strings.Repeat("a", 64)
	const successful = `{"success":[{"id":"00000000-0000-4000-8000-000000000001","status_code":200}]}`
	for _, tc := range []struct {
		name, route, defaultRoute, operations string
		restricted, redacted, want            bool
	}{
		{name: "idle", operations: "{}", want: true},
		{name: "terminal", route: "allow", defaultRoute: "openfga", operations: successful, want: true},
		{name: "default allow", defaultRoute: "allow", operations: "{}", want: true},
		{name: "filtered default route", defaultRoute: "openfga", operations: "{}"},
		{name: "redacted configuration", redacted: true, operations: "{}"},
		{name: "active", operations: `{"running":[{"id":"00000000-0000-4000-8000-000000000001","status_code":103}]}`},
		{name: "unknown status", operations: `{"success":[{"id":"00000000-0000-4000-8000-000000000001","status_code":0}]}`},
		{name: "invalid metadata", operations: "null"},
		{name: "restricted identity", restricted: true, operations: "{}"},
		{name: "filtered authorization route", route: "scriptlet", operations: "{}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var listed atomic.Bool
			client, err := Connect(t.Context(), newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				switch strings.TrimSuffix(r.URL.Path, "/") {
				case "/1.0":
					config := map[string]string{
						"authorization.client.tls":     tc.route,
						"authorization.client.default": tc.defaultRoute,
					}
					if tc.redacted {
						config = map[string]string{"user.ui.fixture": "still disclosed"}
					} else {
						w.Header().Set("ETag", `"fixture-configuration"`)
					}
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{
						"type": "sync", "status_code": 200,
						"metadata": map[string]any{
							"auth": "trusted", "auth_user_method": "tls",
							"auth_user_name": fingerprint, "config": config,
						},
					})
				case "/1.0/certificates/" + fingerprint:
					reply(w, map[string]any{"type": "client", "fingerprint": fingerprint, "restricted": tc.restricted})
				case "/1.0/operations":
					listed.Store(true)
					if r.URL.Query().Get("recursion") != "1" {
						t.Errorf("operation list did not request native status codes")
					}
					reply(w, json.RawMessage(tc.operations))
				default:
					t.Errorf("unexpected Incus read %s", r.URL.Path)
					replyError(w, http.StatusNotFound)
				}
			}))
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			if got := client.NoActiveProjectOperations(t.Context()); got != tc.want {
				t.Fatalf("complete idle inventory = %t; want %t", got, tc.want)
			}
			if listed.Load() && (tc.restricted || tc.redacted || tc.route == "scriptlet" || tc.route == "" && tc.defaultRoute == "openfga") {
				t.Fatal("attempted to use an authorization-filtered list")
			}
		})
	}
}
