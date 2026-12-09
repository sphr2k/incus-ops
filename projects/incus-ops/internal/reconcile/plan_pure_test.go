package reconcile

import (
	"go/parser"
	"go/token"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/ownership"
)

func TestPurePlansMatchApplierAndRequireNoCOSI(t *testing.T) {
	// Verify internal/reconcile/plan_pure.go does not import COSI runtime so
	// CLI and OpenTofu can reuse pure plan/diff/ownership semantics directly.
	fset := token.NewFileSet()
	parsed, err := parser.ParseFile(fset, filepath.Join(".", "plan_pure.go"), nil, parser.ImportsOnly)
	if err != nil {
		t.Fatal(err)
	}
	for _, imp := range parsed.Imports {
		if strings.Contains(imp.Path.Value, "cosi-project") {
			t.Fatalf("plan_pure.go must not import COSI: %s", imp.Path.Value)
		}
	}

	// Volume create plan matches Applier.Volume create payload & owned fields.
	size := "2GiB"
	desc := "app data"
	volSpec := manifest.StorageVolumeFields{
		Description: &desc,
		Config:      &map[string]string{"size": size},
	}
	createPlan, err := PlanVolume(nil, "data", volSpec, nil)
	if err != nil {
		t.Fatal(err)
	}
	if createPlan.Action != PlanCreate || !createPlan.Changed || createPlan.Create.Name != "data" || createPlan.Create.Config["size"] != size {
		t.Fatalf("unexpected volume create plan: %+v", createPlan)
	}

	// Volume update plan preserves foreign fields, updates owned fields, and rejects shrink.
	liveVol := &api.StorageVolume{
		Name:        "data",
		Type:        "custom",
		ContentType: "filesystem",
		StorageVolumePut: api.StorageVolumePut{
			Description: "app data",
			Config: map[string]string{
				"size":            "2GiB",
				"user.foreign":    "keep-me",
				"volatile.custom": "keep-volatile",
			},
		},
	}
	larger := "4GiB"
	growSpec := manifest.StorageVolumeFields{
		Description: &desc,
		Config:      &map[string]string{"size": larger},
	}
	growPlan, err := PlanVolume(liveVol, "data", growSpec, createPlan.Fields)
	if err != nil {
		t.Fatal(err)
	}
	if growPlan.Action != PlanUpdate || !growPlan.Changed || growPlan.Update.Config["size"] != larger || growPlan.Update.Config["user.foreign"] != "keep-me" {
		t.Fatalf("unexpected volume grow plan: %+v", growPlan)
	}

	smaller := "1GiB"
	shrinkSpec := manifest.StorageVolumeFields{
		Description: &desc,
		Config:      &map[string]string{"size": smaller},
	}
	if _, err := PlanVolume(liveVol, "data", shrinkSpec, createPlan.Fields); err != ErrUnsupported {
		t.Fatalf("expected ErrUnsupported for volume shrink, got %v", err)
	}

	// Converged volume returns PlanNoop.
	noopPlan, err := PlanVolume(liveVol, "data", volSpec, createPlan.Fields)
	if err != nil {
		t.Fatal(err)
	}
	if noopPlan.Action != PlanNoop || noopPlan.Changed {
		t.Fatalf("expected PlanNoop for converged volume, got %+v", noopPlan)
	}

	// Instance update plan preserves foreign config, updates owned config, and matches ownership.PlanManagedInstance.
	liveInst := api.Instance{
		Name:       "app",
		Type:       "container",
		StatusCode: api.Stopped,
		InstancePut: api.InstancePut{
			Architecture: "x86_64",
			Config: map[string]string{
				"limits.cpu":   "1",
				"user.foreign": "untouched",
			},
			Devices: map[string]map[string]string{
				"root": {"type": "disk", "path": "/", "pool": "local"},
			},
		},
	}
	lastFields := []ownership.Field{{Kind: ownership.Config, Name: "limits.cpu"}}
	desiredInst := manifest.InstanceFields{
		Config: &map[string]string{"limits.cpu": "2"},
	}
	instPlan, err := PlanInstanceUpdate(liveInst, desiredInst, lastFields)
	if err != nil {
		t.Fatal(err)
	}
	wantPut, wantFields, wantChanged, err := ownership.PlanManagedInstance(liveInst, desiredInst, lastFields)
	if err != nil {
		t.Fatal(err)
	}
	if instPlan.Action != PlanUpdate || instPlan.Changed != wantChanged ||
		!reflect.DeepEqual(instPlan.Payload, wantPut) || !reflect.DeepEqual(instPlan.Fields, wantFields) {
		t.Fatalf("PlanInstanceUpdate diverged from ownership.PlanManagedInstance: got %+v", instPlan)
	}

	// Absent always-owned keys surface as removals with empty After for shared plan review.
	driftLive := liveInst
	driftLive.Config = map[string]string{
		"limits.cpu":                 "1",
		"security.protection.delete": "true",
		"user.foreign":               "untouched",
	}
	emptyDesired := manifest.InstanceFields{}
	removalPlan, err := PlanInstanceUpdate(driftLive, emptyDesired, nil)
	if err != nil {
		t.Fatal(err)
	}
	wantRemoval := []ownership.LimitChange{
		{Key: "limits.cpu", Before: "1", After: ""},
		{Key: "security.protection.delete", Before: "true", After: ""},
	}
	if removalPlan.Action != PlanUpdate || !removalPlan.Changed ||
		!reflect.DeepEqual(removalPlan.Changes, wantRemoval) ||
		removalPlan.Payload.Config["user.foreign"] != "untouched" {
		t.Fatalf("expected shared removal plan, got %+v", removalPlan)
	}

	// PlanProject projects description and config identically.
	proj := manifest.Project{
		Metadata: manifest.Metadata{Name: "demo"},
		Spec: manifest.ProjectSpec{
			Incus: manifest.ProjectFields{
				Description: "demo project",
				Config:      map[string]string{"features.images": "true"},
			},
		},
	}
	gotProj := PlanProject(proj)
	if gotProj.Description != "demo project" || gotProj.Config["features.images"] != "true" {
		t.Fatalf("unexpected PlanProject output: %+v", gotProj)
	}
}

func TestApplierVolumeNoDuplicateWritesOnRetry(t *testing.T) {
	ctx := t.Context()
	applier, native, _, rev, _ := testApplier(t)
	size := "2GiB"
	vol := manifest.StorageVolume{
		Metadata: manifest.Metadata{Name: volumeName, Project: project},
		Spec: manifest.StorageVolumeSpec{
			Pool:  pool,
			Incus: manifest.StorageVolumeFields{Config: &map[string]string{"size": size}},
		},
	}
	if err := applier.Volume(ctx, vol, rev); err != nil {
		t.Fatal(err)
	}
	native.mu.Lock()
	changesAfterFirst := native.changeCount
	native.mu.Unlock()
	if changesAfterFirst != 1 {
		t.Fatalf("expected 1 native write, got %d", changesAfterFirst)
	}
	// Retry the exact same converged volume multiple times: zero duplicate writes.
	for range 3 {
		if err := applier.Volume(ctx, vol, rev); err != nil {
			t.Fatal(err)
		}
	}
	native.mu.Lock()
	changesAfterRetry := native.changeCount
	native.mu.Unlock()
	if changesAfterRetry != changesAfterFirst {
		t.Fatalf("retry issued duplicate writes: %d -> %d", changesAfterFirst, changesAfterRetry)
	}
}
