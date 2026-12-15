package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/resource/typed"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/observer"
)

func TestManagementLimitsOnLocalIncus(t *testing.T) {
	dir := os.Getenv("INCUS_MANAGEMENT_LIMITS_FIXTURE")
	if dir == "" {
		t.Skip("requires a disposable Incus fixture with a running management-limits-fixture container")
	}
	read := func(name string) string {
		t.Helper()
		value, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(value)
	}
	ctx := t.Context()
	project, name := "default", "management-limits-fixture"
	client, err := incusapi.Connect(ctx, incusapi.Config{
		Endpoint: strings.TrimSpace(read("endpoint")), Project: project,
		ServerCertPEM: read("server.crt"), ClientCertPEM: read("client.crt"), ClientKeyPEM: read("client.key"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	native, err := incusapi.NewWriter(client)
	if err != nil {
		t.Fatal(err)
	}
	before, etag, err := native.GetInstance(ctx, name)
	if err != nil || before.Config["limits.memory"] != "1536MiB" || before.StatusCode != api.Running ||
		before.Config["user.fixture"] != "keep" || before.ExpandedConfig["limits.memory"] != "1536MiB" {
		t.Fatalf("fixture is missing live memory drift or foreign config: %v", err)
	}
	owner := uuid.MustParse(strings.TrimSpace(read("owner")))
	identity := strings.Repeat("a", 64)
	key := manifest.Identity{Kind: manifest.InstanceKind, Project: project, Name: name}
	n := node{key: key, instance: &manifest.Instance{}}
	layout := &manifest.IncusOps{Metadata: manifest.Metadata{Project: project},
		Spec: manifest.IncusOpsSpec{ReconcilerRef: manifest.NamedReference{Name: name}}}
	store := state.WrapCore(inmem.NewState())
	active := sourceSpec{Revision: journal.Revision{Commit: strings.Repeat("b", 40)}, Fresh: true,
		graph: &graph{incusOps: layout, handedOff: true, nodes: map[resource.ID]node{nativeID(key): n}}}
	if err := store.Create(ctx, typed.NewResource[sourceSpec, sourceExtension](metadata(sourceType, sourceID), active)); err != nil {
		t.Fatal(err)
	}
	q := workQueue{native: native, st: store, apply: true, controller: owner, managementIdentity: identity}
	if err := q.reconcileManagementRole(ctx, n, active.Revision, ""); err == nil {
		t.Fatal("management write was permitted without observer coverage")
	}
	unchanged, tag, err := native.GetInstance(ctx, name)
	if err != nil || tag != etag || unchanged.Config["limits.memory"] != "1536MiB" {
		t.Fatalf("blocked management reconciliation modified Incus: %v", err)
	}
	if err := store.Create(ctx, observer.NewCoverage(observer.CoverageSpec{
		Scope: observation(key).Scope, Connected: true, Complete: true,
	})); err != nil {
		t.Fatal(err)
	}
	if err := q.reconcileManagementRole(ctx, n, active.Revision, ""); err != nil {
		t.Fatal(err)
	}
	after, updatedTag, err := native.GetInstance(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	if _, set := after.Config["limits.memory"]; set || after.ExpandedConfig["limits.memory"] != "512MiB" ||
		after.StatusCode != api.Running || after.Config["user.fixture"] != "keep" || updatedTag == etag {
		t.Fatal("management reconciliation did not remove the override and retain the profile limit and running instance")
	}
	if err := q.reconcileManagementRole(ctx, n, active.Revision, ""); err != nil {
		t.Fatal(err)
	}
	if _, tag, err := native.GetInstance(ctx, name); err != nil || tag != updatedTag {
		t.Fatalf("second reconcile did not converge: %v", err)
	}
}
