package incusapi

import (
	"errors"
	"net/http"
	"slices"
	"testing"
)

// The endpoint can be another member, such as the database leader. The scoped
// member answers through it and supplies its own architectures.
func TestMemberScopeThroughAnotherClusterMember(t *testing.T) {
	const endpoint, member = "node-a", "node-b"
	known := true
	cfg := newTestMethodServer(t, http.MethodPost, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/1.0/cluster/members/"+member {
			reply(w, map[string]any{"server_name": member, "url": "https://192.0.2.2:8443"})
			return
		}
		if r.URL.Path != "/1.0" {
			replyError(w, http.StatusNotFound)
			return
		}
		name, architectures := endpoint, []string{"x86_64"}
		switch r.URL.Query().Get("target") {
		case "":
		case member:
			if !known {
				replyError(w, http.StatusNotFound)
				return
			}
			name, architectures = member, []string{"aarch64"}
		default:
			t.Errorf("unexpected target %q", r.URL.Query().Get("target"))
		}
		reply(w, map[string]any{"auth": "trusted", "api_extensions": []string{"storage", "projects", "clustering"},
			"environment": map[string]any{"server_clustered": true, "server_name": name, "architectures": architectures}})
	})
	cfg.ClusterMember = member
	client, err := Connect(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	if client.member != member || !slices.Equal(client.architectures, []string{"aarch64"}) {
		t.Fatalf("member %q architectures %v", client.member, client.architectures)
	}
	if client.memberURL != "https://192.0.2.2:8443" {
		t.Fatalf("images would be imported at %q", client.memberURL)
	}
	if _, err := NewWriter(client); err != nil {
		t.Fatal(err)
	}

	known = false
	if _, err := Connect(t.Context(), cfg); !errors.Is(err, ErrClusterMember) {
		t.Fatalf("unknown member: %v", err)
	}
}
