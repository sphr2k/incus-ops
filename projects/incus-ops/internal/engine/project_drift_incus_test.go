package engine

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cosi-project/runtime/pkg/resource/typed"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/deploymentstatus"
	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/reconcile"
)

// TestProjectDriftOnIncusCluster runs against the disposable single-member
// Incus cluster that .ci/project-drift/run prepares. Its owned project still
// grants a network that Git dropped and Incus already deleted (#420). The
// member-scoped reconciler must name the drifted key, correct it and report
// the project verified.
func TestProjectDriftOnIncusCluster(t *testing.T) {
	dir := os.Getenv("INCUS_PROJECT_DRIFT_FIXTURE")
	if dir == "" {
		t.Skip("requires the disposable single-member Incus cluster fixture")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	read := func(name string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(data))
	}
	project, member, keep := read("project"), read("member"), read("keep-network")
	owner, err := uuid.Parse(read("owner"))
	if err != nil {
		t.Fatal(err)
	}
	client, err := incusapi.Connect(ctx, incusapi.Config{
		Endpoint: "https://127.0.0.1:8443", Project: project, ClusterMember: member,
		ServerCertPEM: read("server.crt") + "\n", ClientCertPEM: read("client.crt") + "\n", ClientKeyPEM: read("client.key") + "\n",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	native, err := incusapi.NewWriter(client)
	if err != nil {
		t.Fatal(err)
	}
	liveAccess := func() string {
		t.Helper()
		output, err := exec.CommandContext(ctx, "sudo", "incus", "project", "get", project, "restricted.networks.access").CombinedOutput()
		if err != nil {
			t.Fatalf("read project: %v\n%s", err, output)
		}
		return strings.TrimSpace(string(output))
	}
	if access := liveAccess(); access == keep {
		t.Fatalf("fixture project has no drift: %q", access)
	}

	set, err := manifest.Decode(project, strings.NewReader(`
apiVersion: incus-ops.io/v1alpha1
kind: Project
metadata: {name: `+project+`}
spec:
  incus:
    config:
      restricted: "true"
      restricted.networks.access: "`+keep+`"
---
apiVersion: incus-ops.io/v1alpha1
kind: StorageVolume
metadata: {name: drift-blocked-data}
spec: {pool: local}
`))
	if err != nil {
		t.Fatal(err)
	}
	store, rev := openTestJournalWithActive(t, strings.Repeat("c", 40), set)
	desired, err := compileGraph(set, project, []string{"local"}, reconcile.LaunchConfig{})
	if err != nil {
		t.Fatal(err)
	}
	active := sourceSpec{Fresh: true, Revision: rev, graph: desired}
	st := state.WrapCore(inmem.NewState())
	if err := st.Create(ctx, typed.NewResource[sourceSpec, sourceExtension](metadata(sourceType, sourceID), active)); err != nil {
		t.Fatal(err)
	}
	q := &workQueue{st: st, store: store, native: native, apply: true, project: project, controller: owner}
	publisher := &statusPublisher{runtime: &Runtime{client: client, st: st}, queue: q, project: project,
		binding: journal.Binding{Controller: owner}}
	projectStatus := func() deploymentstatus.Resource {
		t.Helper()
		resources, _ := publisher.resources(ctx, active, set, nil)
		for _, item := range resources {
			if item.Kind == string(manifest.ProjectKind) && item.Name == project {
				return item
			}
		}
		t.Fatal("project missing from deployment status")
		return deploymentstatus.Resource{}
	}

	drifted := []string{"config.restricted.networks.access"}
	checked := q.checkProject(ctx, active)
	if drift, ok := errors.AsType[*incusapi.ProjectDriftError](checked); !ok || !slices.Equal(drift.Fields, drifted) ||
		statusReason(checked) != "managed_project_drifted" {
		t.Fatalf("workloads not blocked by named drift: %v", checked)
	}
	if item := projectStatus(); item.Diff.State != "Drifted" || !slices.Equal(item.Diff.Fields, drifted) {
		t.Fatalf("project status does not name the drifted key: %+v", item.Diff)
	}

	result := q.handleProject(ctx, reconcileTarget{kind: targetProject, id: managedProjectID}, active)
	if result.err != nil || !result.status.Ready {
		t.Fatalf("member-scoped reconciler did not correct project drift: %v", result.err)
	}
	if err := st.Create(ctx, typed.NewResource[actionStatus, statusExtension](metadata(statusType, managedProjectID), result.status)); err != nil {
		t.Fatal(err)
	}
	if access := liveAccess(); access != keep {
		t.Fatalf("live restricted.networks.access = %q, want %q", access, keep)
	}
	if err := q.checkProject(ctx, active); err != nil {
		t.Fatalf("workloads still blocked: %v", err)
	}
	if item := projectStatus(); item.Reconciliation.State != deploymentstatus.Verified || item.Diff.State != "InSync" {
		t.Fatalf("project status after correction: %+v %+v", item.Reconciliation, item.Diff)
	}
}
