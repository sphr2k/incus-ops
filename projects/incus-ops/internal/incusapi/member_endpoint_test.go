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
	var own string
	var direct int
	cfg := newTestMethodServer(t, http.MethodPost, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/1.0/cluster/members/"+member {
			reply(w, map[string]any{"server_name": member, "url": own})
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
			// Both addresses are this fixture. The member is asked about
			// itself once, at its own address.
			direct++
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
	own = cfg.Endpoint
	cfg.ClusterMember = member
	client, err := Connect(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	if client.member != member || !slices.Equal(client.architectures, []string{"aarch64"}) {
		t.Fatalf("member %q architectures %v", client.member, client.architectures)
	}
	if client.memberURL != own || direct != 1 {
		t.Fatalf("member address %q, member asked about itself %d times", client.memberURL, direct)
	}
	if _, err := NewWriter(client); err != nil {
		t.Fatal(err)
	}

	known = false
	if _, err := Connect(t.Context(), cfg); !errors.Is(err, ErrClusterMember) {
		t.Fatalf("unknown member: %v", err)
	}
}
