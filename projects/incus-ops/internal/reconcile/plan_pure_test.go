package reconcile

import (
	"errors"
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

func TestPlanInstanceConfigurationClassifiesLiveChangesAndStops(t *testing.T) {
	const file = "ops-file-example"
	currentDevices := map[string]map[string]string{file: {"type": "disk", "path": "/etc/config", "source": "before"}}
	live := api.Instance{
		Type: "container", StatusCode: api.Running,
		InstancePut: api.InstancePut{
			Architecture: "x86_64",
			Config:       api.ConfigMap{"limits.cpu": "1"},
			Devices:      currentDevices,
		},
	}
	last := []ownership.Field{{Kind: ownership.Config, Name: "limits.cpu"}, {Kind: ownership.Device, Name: file}}
	limit := map[string]string{"limits.cpu": "2"}
	replaced := map[string]map[string]string{file: {"type": "disk", "path": "/etc/config", "source": "after"}}
	architecture := "aarch64"
	allowRestart := true
	for _, tt := range []struct {
		name        string
		fields      manifest.InstanceFields
		restart     *bool
		liveFiles   []string
		wantChanged bool
		wantStop    bool
		wantError   error
	}{
		{name: "unchanged", fields: manifest.InstanceFields{Config: &map[string]string{"limits.cpu": "1"}, Devices: &currentDevices}},
		{name: "live limit", fields: manifest.InstanceFields{Config: &limit, Devices: &currentDevices}, wantChanged: true},
		{name: "authorized file restart", fields: manifest.InstanceFields{Devices: &replaced}, restart: &allowRestart, wantChanged: true, wantStop: true},
		{name: "denied file restart", fields: manifest.InstanceFields{Devices: &replaced}, wantError: ErrFileUpdatePending},
		{name: "static live file", fields: manifest.InstanceFields{Devices: &replaced}, restart: &allowRestart, liveFiles: []string{file}, wantError: ErrLiveFileUpdate},
		{name: "migration", fields: manifest.InstanceFields{Architecture: &architecture, Devices: &currentDevices}, wantError: ownership.ErrImmutableChange},
	} {
		t.Run(tt.name, func(t *testing.T) {
			desired := manifest.InstanceSpec{PowerState: "Running", AllowRestart: tt.restart, Incus: tt.fields}
			plan, stop, err := PlanInstanceConfiguration(live, desired, tt.fields, last, tt.liveFiles, true, false)
			if !errors.Is(err, tt.wantError) || plan.Changed != tt.wantChanged || stop != tt.wantStop {
				t.Fatalf("changed=%t stop=%t error=%v", plan.Changed, stop, err)
			}
			if live.StatusCode != api.Running || live.Devices[file]["source"] != "before" || live.Config["limits.cpu"] != "1" {
				t.Fatal("planning changed the live observation")
			}
		})
	}
}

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

	// Volume update plan removes omitted fields, updates declared fields, and rejects shrink.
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
	liveVol.StorageVolumePut = growPlan.Update
	noopPlan, err := PlanVolume(liveVol, "data", growSpec, growPlan.Fields)
	if err != nil {
		t.Fatal(err)
	}
	if noopPlan.Action != PlanNoop || noopPlan.Changed {
		t.Fatalf("expected PlanNoop for converged volume, got %+v", noopPlan)
	}

	// Instance update plan removes omitted config, updates declared config, and matches ownership.PlanManagedInstance.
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
		removalPlan.Payload.Config["user.foreign"] != "" {
		t.Fatalf("expected shared removal plan, got %+v", removalPlan)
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

func TestPlanInstanceConfigurationColdDriftHonorsStopPolicyAndKeepsLaunch(t *testing.T) {
	launch := api.DevicesMap{
		"ops-launch": {"type": "disk", "path": "/ops-launch", "source": "contracts"},
	}
	live := api.Instance{Type: "container", StatusCode: api.Running, InstancePut: api.InstancePut{
		Config: api.ConfigMap{"security.nesting": "true", "oci.entrypoint": "/ops-init"},
		Devices: api.DevicesMap{
			"ops-launch": launch["ops-launch"],
			"extra":      {"type": "disk", "path": "/extra", "source": "data"},
		},
	}}
	devices := map[string]map[string]string(launch)
	projected := manifest.InstanceFields{
		Config:  &map[string]string{"oci.entrypoint": "/ops-init"},
		Devices: &devices,
	}
	spec := manifest.InstanceSpec{PowerState: "Running"}
	if _, stop, err := PlanInstanceConfiguration(live, spec, projected, nil, nil, true, false); !errors.Is(err, ErrUnsupported) || stop {
		t.Fatalf("unauthorized cold drift: stop=%t err=%v", stop, err)
	}
	spec.AllowRestart = new(bool)
	*spec.AllowRestart = true
	plan, stop, err := PlanInstanceConfiguration(live, spec, projected, nil, nil, true, false)
	if err != nil || !stop || plan.Action != PlanUpdate || plan.Payload.Devices["extra"] != nil ||
		!reflect.DeepEqual(plan.Payload.Devices["ops-launch"], launch["ops-launch"]) ||
		plan.Payload.Config["oci.entrypoint"] != "/ops-init" || plan.Payload.Config["security.nesting"] != "" {
		t.Fatalf("authorized cold drift: plan=%+v stop=%t err=%v", plan, stop, err)
	}
	live.InstancePut = plan.Payload
	next, stop, err := PlanInstanceConfiguration(live, spec, projected, plan.Fields, nil, true, false)
	if err != nil || stop || next.Action != PlanNoop || !reflect.DeepEqual(plan.Fields, next.Fields) {
		t.Fatalf("second pass: plan=%+v stop=%t err=%v", next, stop, err)
	}
}
