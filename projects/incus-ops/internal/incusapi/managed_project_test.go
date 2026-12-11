package incusapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"
)

// projectFixture serves one project for a member-scoped writer and records
// project updates. Projects are cluster-global, so no project request may carry
// a member target.
type projectFixture struct {
	t      *testing.T
	mu     sync.Mutex
	live   api.Project
	reject bool
	puts   []api.ProjectPut
}

func (f *projectFixture) serve(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/1.0":
		reply(w, map[string]any{"auth": "trusted", "api_extensions": []string{"projects"}, "environment": map[string]any{"server_clustered": true, "server_name": "node-a"}})
		return
	case "/1.0/projects/" + testProject:
	default:
		replyError(w, http.StatusNotFound)
		return
	}
	if target := r.URL.Query().Get("target"); target != "" {
		f.t.Errorf("%s %s used member target %q", r.Method, r.URL.Path, target)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.Method {
	case http.MethodGet:
		if f.live.Name == "" {
			replyError(w, http.StatusNotFound)
			return
		}
		reply(w, f.live)
	case http.MethodPut:
		if r.Header.Get("If-Match") != `"rev1"` {
			f.t.Errorf("project update without the read ETag: %q", r.Header.Get("If-Match"))
		}
		var put api.ProjectPut
		if err := json.NewDecoder(r.Body).Decode(&put); err != nil {
			f.t.Error(err)
		}
		f.puts = append(f.puts, put)
		if f.reject {
			replyError(w, http.StatusBadRequest)
			return
		}
		f.live.ProjectPut = put
		reply(w, nil)
	default:
		replyError(w, http.StatusMethodNotAllowed)
	}
}

func memberProjectWriter(t *testing.T, live api.Project) (*Writer, *projectFixture) {
	t.Helper()
	fixture := &projectFixture{t: t, live: live}
	cfg := newTestMethodServer(t, http.MethodPut, fixture.serve)
	cfg.ClusterMember = "node-a"
	client, err := Connect(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	writer, err := NewWriter(client)
	if err != nil {
		t.Fatal(err)
	}
	return writer, fixture
}

// The live project still grants a network that Git removed and Incus already
// deleted (#420). A member-scoped writer must report and correct that drift.
func TestMemberWriterCorrectsProjectDrift(t *testing.T) {
	owner := uuid.New()
	desired := api.ProjectPut{Config: map[string]string{
		"restricted":                 "true",
		"restricted.networks.access": "app-net,lab-ovn",
	}}
	live := api.Project{Name: testProject, ProjectPut: api.ProjectPut{Config: map[string]string{
		"restricted":                 "true",
		"restricted.networks.access": "app-net,deleted-net,lab-ovn",
		"features.images":            "true",
		projectOwnerKey:              owner.String(),
	}}}
	writer, fixture := memberProjectWriter(t, live)

	var drift *ProjectDriftError
	if err := writer.CheckProject(t.Context(), testProject, owner, desired); !errors.As(err, &drift) ||
		!errors.Is(err, ErrManagedProject) || !slices.Equal(drift.Fields, []string{"config.restricted.networks.access"}) {
		t.Fatalf("drift check: %v", err)
	}
	guarded := 0
	if err := writer.EnsureManagedProject(t.Context(), testProject, owner, desired, func() error { guarded++; return nil }); err != nil {
		t.Fatal(err)
	}
	if guarded != 1 || len(fixture.puts) != 1 {
		t.Fatalf("guard calls %d, updates %d", guarded, len(fixture.puts))
	}
	got := fixture.puts[0].Config
	if got["restricted.networks.access"] != "app-net,lab-ovn" || got[projectOwnerKey] != owner.String() || got["features.images"] != "true" {
		t.Fatalf("update did not keep ownership and unmanaged keys: %v", got)
	}
	if !writer.ProjectMatches(t.Context(), testProject, owner, desired) {
		t.Fatal("corrected project does not match")
	}
	if err := writer.EnsureManagedProject(t.Context(), testProject, owner, desired, func() error { t.Error("matched project dispatched"); return nil }); err != nil || len(fixture.puts) != 1 {
		t.Fatalf("matched project: %v, updates %d", err, len(fixture.puts))
	}
}

func TestMemberWriterNamesRejectedProjectDrift(t *testing.T) {
	owner := uuid.New()
	desired := api.ProjectPut{Description: "lab", Config: map[string]string{"restricted.networks.access": "lab-ovn"}}
	writer, fixture := memberProjectWriter(t, api.Project{Name: testProject, ProjectPut: api.ProjectPut{Config: map[string]string{
		"restricted.networks.access": "lab-ovn,in-use-net",
		projectOwnerKey:              owner.String(),
	}}})
	fixture.reject = true

	err := writer.EnsureManagedProject(t.Context(), testProject, owner, desired, func() error { return nil })
	var drift *ProjectDriftError
	if !errors.As(err, &drift) || !errors.Is(err, ErrProjectUpdateRejected) || !errors.Is(err, ErrManagedProject) ||
		!slices.Equal(drift.Fields, []string{"config.restricted.networks.access", "description"}) {
		t.Fatalf("rejected update: %v", err)
	}
}

func TestMemberWriterLeavesForeignProject(t *testing.T) {
	owner := uuid.New()
	desired := api.ProjectPut{Config: map[string]string{"restricted.networks.access": "lab-ovn"}}
	writer, fixture := memberProjectWriter(t, api.Project{Name: testProject, ProjectPut: api.ProjectPut{Config: map[string]string{
		"restricted.networks.access": "lab-ovn,other-net",
		projectOwnerKey:              uuid.NewString(),
	}}})
	noDispatch := func() error { t.Error("foreign project dispatched"); return nil }
	if err := writer.EnsureManagedProject(t.Context(), testProject, owner, desired, noDispatch); !errors.Is(err, ErrManagedProject) || errors.Is(err, ErrProjectDrift) {
		t.Fatalf("foreign project: %v", err)
	}
	if err := writer.CheckProject(t.Context(), testProject, owner, desired); !errors.Is(err, ErrManagedProject) || errors.Is(err, ErrProjectDrift) {
		t.Fatalf("foreign project check: %v", err)
	}
	if len(fixture.puts) != 0 {
		t.Fatal("foreign project updated")
	}
}
