package reconcile

import (
	"errors"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
)

func TestPlanJournalRecoveryInstanceClassifiesMarkers(t *testing.T) {
	controller, source := uuid.MustParse("11111111-1111-1111-1111-111111111111"), uuid.MustParse("22222222-2222-2222-2222-222222222222")
	binding := journal.Binding{Controller: controller, Server: uuid.MustParse("33333333-3333-3333-3333-333333333333"), Source: source}
	resource := uuid.MustParse("44444444-4444-4444-4444-444444444444")
	key := manifest.Identity{Kind: manifest.InstanceKind, Project: "demo", Name: "app"}
	config := map[string]string{"limits.cpu": "1"}
	desired := manifest.Instance{
		Metadata: manifest.Metadata{Name: "app", Project: "demo"},
		Spec: manifest.InstanceSpec{
			RootLifecycle: "Persistent",
			Incus:         manifest.InstanceFields{Type: api.InstanceTypeContainer, Config: &config},
		},
	}
	desiredHash := journal.Hash([]byte(`{"rootLifecycle":"Persistent"}`))
	live := &api.Instance{
		Name: "app", Type: string(api.InstanceTypeContainer), StatusCode: api.Running,
		InstancePut: api.InstancePut{Config: api.ConfigMap{
			"limits.cpu":                  "1",
			"user.incus-ops.owner":        controller.String(),
			"user.incus-ops.source":       source.String(),
			"user.incus-ops.resource-id":  resource.String(),
			"user.incus-ops.desired-hash": string(desiredHash),
		}},
	}

	got := PlanJournalRecoveryInstance(binding, key, live, desired, desiredHash)
	if got.Class != RecoveryRecoverable || got.Marker.Resource != resource || len(got.OwnedFields) != 1 {
		t.Fatalf("expected recoverable marked instance, got %+v", got)
	}

	missing := PlanJournalRecoveryInstance(binding, key, nil, desired, desiredHash)
	if missing.Class != RecoveryMissing {
		t.Fatalf("expected missing, got %s", missing.Class)
	}

	unmarked := *live
	unmarked.Config = api.ConfigMap{"limits.cpu": "1"}
	if got := PlanJournalRecoveryInstance(binding, key, &unmarked, desired, desiredHash); got.Class != RecoveryUnmarked {
		t.Fatalf("expected unmarked, got %s", got.Class)
	}

	foreign := *live
	foreign.Config = api.ConfigMap{
		"user.incus-ops.owner":        uuid.MustParse("99999999-9999-9999-9999-999999999999").String(),
		"user.incus-ops.source":       source.String(),
		"user.incus-ops.resource-id":  resource.String(),
		"user.incus-ops.desired-hash": string(desiredHash),
	}
	if got := PlanJournalRecoveryInstance(binding, key, &foreign, desired, desiredHash); got.Class != RecoveryForeign {
		t.Fatalf("expected foreign, got %s", got.Class)
	}

	clone := func(base *api.Instance) *api.Instance {
		copy := *base
		copy.Config = maps.Clone(base.Config)
		return &copy
	}
	drifted := clone(live)
	drifted.Config["user.incus-ops.desired-hash"] = string(journal.Hash([]byte("other")))
	if got := PlanJournalRecoveryInstance(binding, key, drifted, desired, desiredHash); got.Class != RecoveryDrifted || got.Reason != "desired_hash_differs" {
		t.Fatalf("expected desired-hash drift, got %+v", got)
	}

	fieldDrift := clone(live)
	fieldDrift.Config["limits.cpu"] = "2"
	if got := PlanJournalRecoveryInstance(binding, key, fieldDrift, desired, desiredHash); got.Class != RecoveryDrifted || got.Reason != "managed_fields_differ" {
		t.Fatalf("expected managed field drift, got %+v", got)
	}

	malformed := clone(live)
	malformed.Config["user.incus-ops.owner"] = "not-a-uuid"
	if got := PlanJournalRecoveryInstance(binding, key, malformed, desired, desiredHash); got.Class != RecoveryMalformed {
		t.Fatalf("expected malformed, got %s", got.Class)
	}
}

func TestFinalizeJournalRecoveryPlanMarksDuplicatesAndHashesApproval(t *testing.T) {
	binding := journal.Binding{
		Controller: uuid.MustParse("11111111-1111-1111-1111-111111111111"),
		Server:     uuid.MustParse("22222222-2222-2222-2222-222222222222"),
		Source:     uuid.MustParse("33333333-3333-3333-3333-333333333333"),
	}
	rev := journal.Revision{Commit: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
	resource := uuid.MustParse("44444444-4444-4444-4444-444444444444")
	item := func(name string, class RecoveryClass) RecoveryItem {
		return RecoveryItem{
			Key:   manifest.Identity{Kind: manifest.InstanceKind, Project: "demo", Name: name},
			Class: class, Marker: journal.Marker{Controller: binding.Controller, Source: binding.Source, Resource: resource, Desired: journal.Hash([]byte(name))},
			DesiredHash: journal.Hash([]byte(name)), LiveHash: journal.Hash([]byte("live-" + name)),
		}
	}
	plan := FinalizeJournalRecoveryPlan(binding, rev, []RecoveryItem{
		item("b", RecoveryRecoverable),
		item("a", RecoveryRecoverable),
		{Key: manifest.Identity{Kind: manifest.InstanceKind, Project: "demo", Name: "gone"}, Class: RecoveryMissing},
	})
	if plan.Recoverable != 0 {
		t.Fatalf("duplicate resource ids must not stay recoverable: %+v", plan.Items)
	}
	for _, item := range plan.Items[:2] {
		if item.Class != RecoveryDuplicate {
			t.Fatalf("expected duplicate classification, got %+v", item)
		}
	}
	unique := uuid.MustParse("55555555-5555-5555-5555-555555555555")
	ok := item("ok", RecoveryRecoverable)
	ok.Marker.Resource = unique
	plan = FinalizeJournalRecoveryPlan(binding, rev, []RecoveryItem{ok})
	if plan.Recoverable != 1 || plan.Approval == "" {
		t.Fatalf("expected one recoverable approval, got %+v", plan)
	}
	again := FinalizeJournalRecoveryPlan(binding, rev, []RecoveryItem{ok})
	if again.Approval != plan.Approval {
		t.Fatal("approval digest must be stable")
	}
	changed := ok
	changed.LiveHash = journal.Hash([]byte("changed-live"))
	if FinalizeJournalRecoveryPlan(binding, rev, []RecoveryItem{changed}).Approval == plan.Approval {
		t.Fatal("live projection changes must invalidate the approval digest")
	}
	memberA, memberB := ok, ok
	memberA.Key.Member, memberB.Key.Member = "node-a", "node-b"
	if FinalizeJournalRecoveryPlan(binding, rev, []RecoveryItem{memberA}).Approval ==
		FinalizeJournalRecoveryPlan(binding, rev, []RecoveryItem{memberB}).Approval {
		t.Fatal("member identity must participate in the approval digest")
	}

	unsupported := item("ghost", RecoveryUnsupported)
	unsupported.Marker.Resource = unique
	plan = FinalizeJournalRecoveryPlan(binding, rev, []RecoveryItem{ok, unsupported})
	if plan.Recoverable != 0 {
		t.Fatalf("unsupported duplicate must demote recoverable peer: %+v", plan.Items)
	}
	for _, got := range plan.Items {
		if got.Class != RecoveryDuplicate {
			t.Fatalf("expected duplicate for unsupported collision, got %+v", got)
		}
	}
}

func TestApplyJournalRecoverySeedsOwnershipWithoutNativeWrites(t *testing.T) {
	a, native, store, rev, _ := testApplier(t)
	ctx := t.Context()
	binding := store.Binding()
	desired := desiredInstance()
	desired.Spec.Incus.Source = nil
	desiredHash, err := digest(desired.Spec)
	if err != nil {
		t.Fatal(err)
	}
	resource := uuid.MustParse("44444444-4444-4444-4444-444444444444")
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	native.change(func(f *fixture) {
		f.workload = &api.Instance{
			Name: name, Project: project, Type: string(api.InstanceTypeContainer), StatusCode: api.Running, CreatedAt: created,
			InstancePut: api.InstancePut{Config: api.ConfigMap{
				"limits.cpu":                  "1",
				"user.foreign":                "preserve",
				"volatile.uuid":               uuid.New().String(),
				"user.incus-ops.owner":        binding.Controller.String(),
				"user.incus-ops.source":       binding.Source.String(),
				"user.incus-ops.resource-id":  resource.String(),
				"user.incus-ops.desired-hash": string(desiredHash),
			}},
		}
		f.volume = &api.StorageVolume{
			Name: volumeName, Project: project, Type: "custom", ContentType: "filesystem", CreatedAt: created,
			StorageVolumePut: api.StorageVolumePut{Config: api.ConfigMap{
				"user.incus-ops.owner":        binding.Controller.String(),
				"user.incus-ops.source":       binding.Source.String(),
				"user.incus-ops.resource-id":  uuid.MustParse("55555555-5555-5555-5555-555555555555").String(),
				"user.incus-ops.desired-hash": "",
			}},
		}
	})
	volDesired := manifest.StorageVolume{
		Metadata: manifest.Metadata{Name: volumeName, Project: project},
		Spec:     manifest.StorageVolumeSpec{Pool: pool, Incus: manifest.StorageVolumeFields{ContentType: "filesystem"}},
	}
	volHash, err := digest(volDesired.Spec)
	if err != nil {
		t.Fatal(err)
	}
	native.change(func(f *fixture) {
		f.volume.Config["user.incus-ops.desired-hash"] = string(volHash)
	})
	targets := []RecoveryTarget{
		{Key: instanceKey, Instance: &desired},
		{Key: volumeKey, Volume: &volDesired},
	}
	plan, err := a.ApplyJournalRecovery(ctx, targets, rev, nil)
	if !errors.Is(err, ErrJournalRecoveryApproval) || plan.Recoverable != 2 || plan.Approval == "" {
		t.Fatalf("plan-only recovery returned %+v, %v", plan, err)
	}
	baseline := 0
	native.change(func(f *fixture) { baseline = f.changeCount })
	if _, err := a.ApplyJournalRecovery(ctx, targets, rev, []journal.Digest{plan.Approval}); err != nil {
		t.Fatal(err)
	}
	native.change(func(f *fixture) {
		if f.changeCount != baseline {
			t.Fatalf("journal recovery mutated Incus: writes %d", f.changeCount-baseline)
		}
	})
	for _, key := range []manifest.Identity{instanceKey, volumeKey} {
		entry, err := store.Get(ctx, key)
		if err != nil || entry.Applied == nil || entry.Pending != nil {
			t.Fatalf("missing recovered ownership for %v: %+v, %v", key, entry, err)
		}
	}
	inst, err := store.Get(ctx, instanceKey)
	if err != nil || inst.Applied.Marker.Resource != resource {
		t.Fatalf("instance resource id not preserved: %+v, %v", inst.Applied, err)
	}
	native.change(func(f *fixture) {
		f.workload.Config["limits.cpu"] = "9"
		f.etag++
	})
	if _, err := a.ApplyJournalRecovery(ctx, targets, rev, []journal.Digest{plan.Approval}); !errors.Is(err, ErrJournalRecoveryApproval) && !errors.Is(err, ErrJournalRecoveryUnavailable) {
		t.Fatalf("drifted live object accepted stale approval: %v", err)
	}
}

func TestApplyJournalRecoveryRejectsForeignAndDuplicate(t *testing.T) {
	a, native, store, rev, _ := testApplier(t)
	ctx := t.Context()
	binding := store.Binding()
	desired := desiredInstance()
	desired.Spec.Incus.Source = nil
	desiredHash, err := digest(desired.Spec)
	if err != nil {
		t.Fatal(err)
	}
	shared := uuid.MustParse("66666666-6666-6666-6666-666666666666")
	native.change(func(f *fixture) {
		f.workload = &api.Instance{
			Name: name, Project: project, Type: string(api.InstanceTypeContainer), StatusCode: api.Running, CreatedAt: time.Now(),
			InstancePut: api.InstancePut{Config: api.ConfigMap{
				"limits.cpu": "1",
				"user.incus-ops.owner":        uuid.MustParse("99999999-9999-9999-9999-999999999999").String(),
				"user.incus-ops.source":       binding.Source.String(),
				"user.incus-ops.resource-id":  shared.String(),
				"user.incus-ops.desired-hash": string(desiredHash),
			}},
		}
	})
	plan, err := a.ApplyJournalRecovery(ctx, []RecoveryTarget{{Key: instanceKey, Instance: &desired}}, rev, nil)
	if !errors.Is(err, ErrJournalRecoveryApproval) || plan.Recoverable != 0 {
		t.Fatalf("foreign marker must not be recoverable: %+v, %v", plan, err)
	}
	entry, err := store.Get(ctx, instanceKey)
	if err != nil || entry.Applied != nil {
		t.Fatalf("foreign marker wrote ownership: %+v, %v", entry, err)
	}
}

func TestApplyJournalRecoverySeedsOCIRootSource(t *testing.T) {
	a, native, store, rev, _ := testApplier(t)
	ctx := t.Context()
	binding := store.Binding()
	desired := desiredInstance()
	desiredHash, err := digest(desired.Spec)
	if err != nil {
		t.Fatal(err)
	}
	wantRoot, err := digest(desired.Spec.Incus.Source)
	if err != nil {
		t.Fatal(err)
	}
	resource := uuid.MustParse("77777777-7777-7777-7777-777777777777")
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	native.change(func(f *fixture) {
		f.workload = &api.Instance{
			Name: name, Project: project, Type: string(api.InstanceTypeContainer), StatusCode: api.Running, CreatedAt: created,
			InstancePut: api.InstancePut{Config: api.ConfigMap{
				"limits.cpu":                  "1",
				"volatile.base_image":         strings.Repeat("b", 64),
				"user.incus-ops.owner":        binding.Controller.String(),
				"user.incus-ops.source":       binding.Source.String(),
				"user.incus-ops.resource-id":  resource.String(),
				"user.incus-ops.desired-hash": string(desiredHash),
			}},
		}
	})
	targets := []RecoveryTarget{{Key: instanceKey, Instance: &desired}}
	plan, err := a.ApplyJournalRecovery(ctx, targets, rev, nil)
	if !errors.Is(err, ErrJournalRecoveryApproval) || plan.Recoverable != 1 {
		t.Fatalf("OCI recovery plan returned %+v, %v", plan, err)
	}
	if _, err := a.ApplyJournalRecovery(ctx, targets, rev, []journal.Digest{plan.Approval}); err != nil {
		t.Fatal(err)
	}
	entry, err := store.Get(ctx, instanceKey)
	if err != nil || entry.Applied == nil || entry.Applied.RootSource != wantRoot {
		t.Fatalf("OCI RootSource not recovered: %+v, %v", entry.Applied, err)
	}
}
