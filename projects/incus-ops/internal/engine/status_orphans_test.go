package engine

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/deploymentstatus"
	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/observer"
)

type orphanInventoryFixture struct {
	instance     *api.Instance
	instanceErr  error
	volume       *api.StorageVolume
	volumeErr    error
	operation    *api.Operation
	operationErr error
	idle         bool
}

func (f orphanInventoryFixture) GetInstance(context.Context, string) (*api.Instance, string, error) {
	return f.instance, "", f.instanceErr
}

func (f orphanInventoryFixture) GetCustomVolume(context.Context, string, string) (*api.StorageVolume, string, error) {
	return f.volume, "", f.volumeErr
}

func (f orphanInventoryFixture) Operation(context.Context, uuid.UUID) (*api.Operation, error) {
	return f.operation, f.operationErr
}

func (f orphanInventoryFixture) NoActiveProjectOperations(context.Context) bool {
	return f.idle
}

func TestOrphanAbsenceRequiresNativeEvidence(t *testing.T) {
	id := uuid.New()
	missing := api.StatusErrorf(http.StatusNotFound, "fixture")
	forbidden := api.StatusErrorf(http.StatusForbidden, "fixture")
	for _, tc := range []struct {
		name   string
		mutate func(*orphanEvidence, *journal.Entry, *orphanInventoryFixture)
		want   bool
	}{
		{"expired operation", func(_ *orphanEvidence, _ *journal.Entry, f *orphanInventoryFixture) { f.operationErr = missing }, true},
		{"terminal operation", func(_ *orphanEvidence, _ *journal.Entry, f *orphanInventoryFixture) {
			f.operation = &api.Operation{ID: id.String(), StatusCode: api.Failure}
		}, true},
		{"active operation", func(_ *orphanEvidence, _ *journal.Entry, f *orphanInventoryFixture) {
			f.operation = &api.Operation{ID: id.String(), StatusCode: api.Running}
		}, false},
		{"mismatched operation", func(_ *orphanEvidence, _ *journal.Entry, f *orphanInventoryFixture) {
			f.operation = &api.Operation{ID: uuid.NewString(), StatusCode: api.Success}
		}, false},
		{"operation read forbidden", func(_ *orphanEvidence, _ *journal.Entry, f *orphanInventoryFixture) { f.operationErr = forbidden }, false},
		{"missing ID with idle inventory", func(_ *orphanEvidence, e *journal.Entry, f *orphanInventoryFixture) {
			e.Pending.Operation = uuid.Nil
			e.Pending.Phase = journal.Uncertain
			f.idle = true
		}, true},
		{"missing ID without idle inventory", func(_ *orphanEvidence, e *journal.Entry, _ *orphanInventoryFixture) {
			e.Pending.Operation = uuid.Nil
			e.Pending.Phase = journal.Uncertain
		}, false},
		{"instance read forbidden", func(_ *orphanEvidence, _ *journal.Entry, f *orphanInventoryFixture) {
			f.operationErr = missing
			f.instanceErr = forbidden
		}, false},
		{"live instance", func(_ *orphanEvidence, _ *journal.Entry, f *orphanInventoryFixture) {
			f.operationErr = missing
			f.instanceErr = nil
			f.instance = &api.Instance{}
		}, false},
		{"current operation", func(e *orphanEvidence, j *journal.Entry, f *orphanInventoryFixture) {
			j.Pending.Revision = e.source.Revision
			f.operationErr = missing
		}, false},
		{"submitting operation", func(_ *orphanEvidence, e *journal.Entry, f *orphanInventoryFixture) {
			e.Pending.Phase = journal.Submitting
			f.operationErr = missing
		}, false},
		{"older committed operation", func(_ *orphanEvidence, e *journal.Entry, _ *orphanInventoryFixture) {
			e.Applied = &journal.Applied{Revision: e.Pending.Revision}
			e.Pending = nil
		}, true},
		{"accepted instance", func(e *orphanEvidence, j *journal.Entry, f *orphanInventoryFixture) {
			e.source.graph.nodes[nativeID(j.Key)] = node{}
			f.operationErr = missing
		}, false},
		{"required by active resource", func(e *orphanEvidence, j *journal.Entry, f *orphanInventoryFixture) {
			e.source.graph.nodes["dependency-fixture"] = node{requires: []observer.Key{observation(j.Key)}}
			f.operationErr = missing
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry := journal.Entry{Key: manifest.Identity{Kind: manifest.InstanceKind, Project: "example", Name: "old"},
				Pending: &journal.Intent{Operation: id, Phase: journal.Submitted, Revision: journal.Revision{Commit: strings.Repeat("a", 40), Generation: 1}}}
			evidence := orphanEvidence{ctx: t.Context(), project: "example", source: sourceSpec{Fresh: true,
				Revision: journal.Revision{Commit: strings.Repeat("b", 40), Generation: 2}, graph: &graph{nodes: map[resource.ID]node{}}}}
			fixture := orphanInventoryFixture{instanceErr: missing}
			tc.mutate(&evidence, &entry, &fixture)
			evidence.native = fixture
			if got := evidence.absent(entry); got != tc.want {
				t.Fatalf("orphan absence = %t; want %t", got, tc.want)
			}
		})
	}
}

func TestOrphanVolumeAbsenceRequiresNativeEvidence(t *testing.T) {
	missing := api.StatusErrorf(http.StatusNotFound, "fixture")
	forbidden := api.StatusErrorf(http.StatusForbidden, "fixture")
	operationID := uuid.New()
	for _, tc := range []struct {
		name   string
		mutate func(*orphanEvidence, *journal.Entry, *orphanInventoryFixture)
		want   bool
	}{
		{"missing volume", func(_ *orphanEvidence, _ *journal.Entry, f *orphanInventoryFixture) { f.volumeErr = missing }, true},
		{"live volume", func(_ *orphanEvidence, _ *journal.Entry, f *orphanInventoryFixture) {
			f.volume = &api.StorageVolume{}
		}, false},
		{"volume read forbidden", func(_ *orphanEvidence, _ *journal.Entry, f *orphanInventoryFixture) { f.volumeErr = forbidden }, false},
		{"empty pool", func(_ *orphanEvidence, e *journal.Entry, f *orphanInventoryFixture) {
			e.Key.Pool = ""
			f.volumeErr = missing
		}, false},
		{"accepted volume", func(e *orphanEvidence, j *journal.Entry, f *orphanInventoryFixture) {
			e.source.graph.nodes[nativeID(j.Key)] = node{}
			f.volumeErr = missing
		}, false},
		{"required by active instance", func(e *orphanEvidence, j *journal.Entry, f *orphanInventoryFixture) {
			e.source.graph.nodes["dependency-fixture"] = node{requires: []observer.Key{observation(j.Key)}}
			f.volumeErr = missing
		}, false},
		{"management volume", func(_ *orphanEvidence, e *journal.Entry, f *orphanInventoryFixture) {
			e.Key.Name = "ops-certs"
			f.volumeErr = missing
		}, false},
		{"current revision", func(e *orphanEvidence, j *journal.Entry, f *orphanInventoryFixture) {
			j.Applied.Revision = e.source.Revision
			f.volumeErr = missing
		}, false},
		{"active pending operation", func(_ *orphanEvidence, e *journal.Entry, f *orphanInventoryFixture) {
			e.Applied = nil
			e.Pending = &journal.Intent{Operation: operationID, Phase: journal.Submitted,
				Revision: journal.Revision{Commit: strings.Repeat("a", 40), Generation: 1}}
			f.operation = &api.Operation{ID: operationID.String(), StatusCode: api.Running}
			f.volumeErr = missing
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry := journal.Entry{Key: manifest.Identity{Kind: manifest.StorageVolumeKind, Project: "example", Pool: "local", Name: "old"},
				Applied: &journal.Applied{Revision: journal.Revision{Commit: strings.Repeat("a", 40), Generation: 1}}}
			evidence := orphanEvidence{ctx: t.Context(), project: "example", source: sourceSpec{Fresh: true,
				Revision: journal.Revision{Commit: strings.Repeat("b", 40), Generation: 2}, graph: &graph{nodes: map[resource.ID]node{}}}}
			fixture := orphanInventoryFixture{}
			tc.mutate(&evidence, &entry, &fixture)
			evidence.native = fixture
			if got := evidence.absent(entry); got != tc.want {
				t.Fatalf("volume orphan absence = %t; want %t", got, tc.want)
			}
		})
	}
}

func TestResumingPruneDoesNotReportBlockedVolumeDeleteAsRetention(t *testing.T) {
	ctx := t.Context()
	fake := newFakeMembers(t, true)
	client, err := incusapi.Connect(ctx, fake.config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	key := manifest.Identity{Kind: manifest.StorageVolumeKind, Project: "lab", Pool: "local", Name: "data"}
	applied := &journal.Applied{Retained: true, DeletionPolicy: "Delete"}
	entries := map[manifest.Identity]journal.Entry{key: {Key: key, Applied: applied}}
	publisher := &statusPublisher{runtime: &Runtime{client: client, st: state.WrapCore(inmem.NewState())}, project: key.Project}
	enabled := false
	set := manifest.Set{IncusOps: &manifest.IncusOps{APIVersion: manifest.LifecycleVersion, Spec: manifest.IncusOpsSpec{Prune: &enabled}}}
	active := sourceSpec{Fresh: true, graph: &graph{incusOps: set.IncusOps}}
	check := func(wantState, wantReason string) {
		t.Helper()
		items, _ := publisher.resources(ctx, active, set, entries, nil, nil, nil)
		for _, item := range items {
			if item.Kind == string(key.Kind) && item.Name == key.Name {
				if item.Reconciliation.State != wantState || item.Reconciliation.Reason != wantReason {
					t.Fatalf("volume status %+v, want %s %s", item.Reconciliation, wantState, wantReason)
				}
				return
			}
		}
		t.Fatal("missing retired volume")
	}
	check(deploymentstatus.Verified, "resource_retained")
	enabled = true
	check(deploymentstatus.Pending, "volume_delete_identity_unverified")
	applied.DeletionPolicy = "Retain"
	check(deploymentstatus.Verified, "resource_retained")
}
