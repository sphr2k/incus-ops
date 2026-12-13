//go:build linux || darwin

package engine

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/resource/typed"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	pb "github.com/sphr2k/incus-ops/internal/brokercontrol/wire/v1"
	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/observer"
	"github.com/sphr2k/incus-ops/internal/policy"
)

type policyReaderFixture struct {
	live      *api.Instance
	readErr   error
	launchErr error
}

func (f policyReaderFixture) GetInstance(context.Context, string) (*api.Instance, string, error) {
	return f.live, `"fixture"`, f.readErr
}

func (f policyReaderFixture) OCIArgv(context.Context, *api.Instance) ([]string, error) {
	return []string{"fixture"}, f.launchErr
}

func TestPolicyRevokesRemovedBindingWhenAnotherReadFails(t *testing.T) {
	ctx := t.Context()
	epoch := uuid.New()
	publications := make(chan []byte, 1)
	fixture := testBrokerControl{apply: func(req *pb.PolicyRequest) (*pb.PolicyReceipt, error) {
		publications <- req.GetCanonicalBundle()
		return &pb.PolicyReceipt{Accepted: req.GetRevision()}, nil
	}}
	client := startTestBrokerControl(t, testControlDir(t), fixture)
	store := newPolicyJournal(t)
	a := manifest.Identity{Kind: manifest.InstanceKind, Project: "example", Name: "old"}
	b := manifest.Identity{Kind: manifest.InstanceKind, Project: "example", Name: "keep"}
	current, err := store.ActivateSnapshotWithBindings(ctx, journal.Revision{}, strings.Repeat("a", 40), 2, []manifest.Identity{a, b})
	if err != nil {
		t.Fatal(err)
	}
	before, err := store.PreparePolicy(ctx, current, epoch, []policy.Binding{
		ownedPolicyGrant(t, store, current, a),
		ownedPolicyGrant(t, store, current, b),
	})
	if err != nil {
		t.Fatalf("setup policy publication failed: %v", err)
	}
	previous, err := policy.DecodeBundle(before.Data)
	if err != nil || len(previous.Bundle.Bindings) != 2 {
		t.Fatal("expected prior grants for both workloads")
	}
	var retainedID string
	for _, binding := range previous.Bundle.Bindings {
		if binding.Instance == b.Name {
			retainedID = binding.ID
		}
	}

	next, err := store.ActivateSnapshotWithBindings(ctx, current, strings.Repeat("b", 40), 1, []manifest.Identity{b})
	if err != nil {
		t.Fatal(err)
	}
	cache := state.WrapCore(inmem.NewState())
	targetNode := node{key: b, binding: &manifest.InstanceBinding{
		Provider: policy.Doppler, Env: map[string]string{"APP_KEY": "FIXTURE_KEY"},
	}}
	active := sourceSpec{Revision: next, Fresh: true, graph: &graph{nodes: map[resource.ID]node{nativeID(b): targetNode}}}
	if err := cache.Create(ctx, typed.NewResource[sourceSpec, sourceExtension](metadata(sourceType, sourceID), active)); err != nil {
		t.Fatal(err)
	}
	publisher := policyController{store: store, native: policyReaderFixture{readErr: errors.New("synthetic API read failure")}, rpc: client, st: cache, epoch: epoch}
	publisher.sync(ctx)
	if len(publications) != 1 {
		t.Fatal("controller did not submit the revised policy")
	}
	got, err := policy.DecodeBundle(<-publications)
	if err != nil || got.Revision.Generation <= before.Revision.Generation ||
		len(got.Bundle.Bindings) != 1 || got.Bundle.Bindings[0].ID != retainedID {
		t.Fatalf("unrelated failed read prevented independent revocation: %v", err)
	}
}

func TestPolicyRequiresReadableOCILaunchForNewGrant(t *testing.T) {
	ctx := t.Context()
	key := manifest.Identity{Kind: manifest.InstanceKind, Project: "example", Name: "workload"}
	store := newPolicyJournal(t)
	revision, err := store.ActivateSnapshotWithBindings(ctx, journal.Revision{}, strings.Repeat("a", 40), 1, []manifest.Identity{key})
	if err != nil {
		t.Fatal(err)
	}
	nativeUUID := uuid.NewString()
	grant := ownedPolicyGrantForUUID(t, store, revision, key, nativeUUID)
	entry, err := store.Get(ctx, key)
	if err != nil || entry.Applied == nil {
		t.Fatal("owned fixture was not journaled")
	}
	config := entry.Applied.Marker.Values()
	config["volatile.uuid"] = nativeUUID
	config["image.type"] = "oci"
	config["boot.autostart"] = "false"
	live := &api.Instance{InstancePut: api.InstancePut{Config: config}, ExpandedConfig: config,
		Name: key.Name, Project: key.Project, Type: "container", StatusCode: api.Stopped}
	desired := &graph{nodes: map[resource.ID]node{nativeID(key): {key: key, binding: &manifest.InstanceBinding{
		Provider: policy.Doppler, Env: map[string]string{"APP_KEY": "FIXTURE_KEY"},
	}}}}
	c := policyController{store: store, native: policyReaderFixture{live: live, launchErr: incusapi.ErrOCINativeInit}}
	if grants, reason, err := c.grants(ctx, desired, nil); err != nil || len(grants) != 0 || reason != "policy_launch_unavailable" {
		t.Fatalf("unwrappable OCI launch received a grant: %v", err)
	}
	c.native = policyReaderFixture{live: live}
	if grants, reason, err := c.grants(ctx, desired, nil); err != nil || len(grants) != 1 || reason != "" {
		t.Fatalf("valid OCI launch did not receive a grant: %v", err)
	}
	for _, other := range []string{uuid.NewString(), ""} {
		config["volatile.uuid"] = other
		if grants, _, err := c.grants(ctx, desired, []policy.Binding{grant}); err != nil || len(grants) != 0 || markerMatches(config, entry) {
			t.Fatalf("a copied marker qualified for an old grant or in-sync status: %v", err)
		}
	}
}

func TestPolicyRefreshKeepsUnchangedBindingForSameNativeIncarnation(t *testing.T) {
	ctx := t.Context()
	key := manifest.Identity{Kind: manifest.InstanceKind, Project: "example", Name: "workload"}
	store := newPolicyJournal(t)
	revision, err := store.ActivateSnapshotWithBindings(ctx, journal.Revision{}, strings.Repeat("a", 40), 1, []manifest.Identity{key})
	if err != nil {
		t.Fatal(err)
	}
	epoch := uuid.New()
	nativeUUID := uuid.NewString()
	grant := ownedPolicyGrantForUUID(t, store, revision, key, nativeUUID)
	previous, err := store.PreparePolicy(ctx, revision, epoch, []policy.Binding{grant})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := policy.DecodeBundle(previous.Data)
	if err != nil || len(snapshot.Bundle.Bindings) != 1 {
		t.Fatalf("expected a published binding: %v", err)
	}
	entry, err := store.Get(ctx, key)
	if err != nil || entry.Applied == nil {
		t.Fatalf("expected an applied workload: %v", err)
	}
	config := entry.Applied.Marker.Values()
	config["volatile.uuid"] = nativeUUID
	config["image.type"] = "oci"
	config["boot.autostart"] = "false"
	live := &api.Instance{InstancePut: api.InstancePut{Config: config}, ExpandedConfig: config,
		Name: key.Name, Project: key.Project, Type: "container", StatusCode: api.Stopped}
	desired := &graph{nodes: map[resource.ID]node{nativeID(key): {key: key, binding: &manifest.InstanceBinding{
		Provider: policy.Doppler, Env: map[string]string{"APP_KEY": "FIXTURE_KEY"},
	}}}}
	controller := &policyController{store: store, native: policyReaderFixture{live: live}}
	grants, reason, err := controller.grants(ctx, desired, snapshot.Bundle.Bindings)
	if err != nil || reason != "" || len(grants) != 1 {
		t.Errorf("refresh dropped the unchanged grant: %q, %v", reason, err)
	}
	config["volatile.uuid"] = uuid.NewString()
	grants, _, err = controller.grants(ctx, desired, snapshot.Bundle.Bindings)
	if err != nil || len(grants) != 0 {
		t.Errorf("refresh kept the grant for a foreign native incarnation: %v", err)
	}
}

func TestRemovedBindingAllowsRetentionButNotOrdinaryPower(t *testing.T) {
	ctx := t.Context()
	key := manifest.Identity{Kind: manifest.InstanceKind, Project: "example", Name: "previously-bound"}
	store := newPolicyJournal(t)
	first, err := store.ActivateSnapshotWithBindings(ctx, journal.Revision{}, strings.Repeat("a", 40), 1, []manifest.Identity{key})
	if err != nil {
		t.Fatal(err)
	}
	next, err := store.ActivateSnapshot(ctx, first, strings.Repeat("b", 40), 1)
	if err != nil {
		t.Fatal(err)
	}
	cache := state.WrapCore(inmem.NewState())
	item := typed.NewResource[sourceSpec, sourceExtension](metadata(sourceType, sourceID), sourceSpec{
		Fresh: true, Revision: next, graph: &graph{},
	})
	if err := cache.Create(ctx, item); err != nil {
		t.Fatal(err)
	}
	scope := observation(key).Scope
	coverage := observer.NewCoverage(observer.CoverageSpec{Scope: scope, Connected: true, Complete: true})
	if err := cache.Create(ctx, coverage); err != nil {
		t.Fatal(err)
	}
	q := workQueue{st: cache, store: store, apply: true}
	if err := q.retainGuard(ctx, key, next); err != nil {
		t.Fatalf("non-mutating retention blocked: %v", err)
	}
	if err := q.guard(ctx, key, next); err == nil {
		t.Fatal("removed bound instance gained ordinary mutation authority")
	}
}

func TestIncusOpsSnapshotWaitsForHandoffBeforePolicyPublication(t *testing.T) {
	ctx := t.Context()
	store := newPolicyJournal(t)
	revision, err := store.ActivateSnapshot(ctx, journal.Revision{}, strings.Repeat("a", 40), 1)
	if err != nil {
		t.Fatal(err)
	}
	cache := state.WrapCore(inmem.NewState())
	item := typed.NewResource[sourceSpec, sourceExtension](metadata(sourceType, sourceID), sourceSpec{
		Fresh: true, Revision: revision, graph: &graph{incusOps: &manifest.IncusOps{}},
	})
	if err := cache.Create(ctx, item); err != nil {
		t.Fatal(err)
	}
	controller := &policyController{st: cache, store: store, epoch: uuid.New()}
	status := controller.sync(ctx)
	if status.Source != revision || status.Reason != "management_handoff_unavailable" || status.Revision.Valid() {
		t.Fatalf("unexpected policy status before handoff: %+v", status)
	}
	publication, err := store.PreparedPolicy(ctx, controller.epoch)
	if err != nil || publication.Revision.Valid() {
		t.Fatalf("policy publication changed before handoff: %v", err)
	}
}

func newPolicyJournal(t *testing.T) *journal.Journal {
	t.Helper()
	store, err := journal.Initialize(t.Context(), filepath.Join(t.TempDir(), "journal"),
		journal.Binding{Controller: uuid.New(), Server: uuid.New(), Source: uuid.New()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func ownedPolicyGrant(t *testing.T, store *journal.Journal, rev journal.Revision, key manifest.Identity) policy.Binding {
	t.Helper()
	return ownedPolicyGrantForUUID(t, store, rev, key, "")
}

func ownedPolicyGrantForUUID(t *testing.T, store *journal.Journal, rev journal.Revision, key manifest.Identity, nativeUUID string) policy.Binding {
	t.Helper()
	ctx := t.Context()
	req := journal.Request{
		Key: key, Revision: rev, Action: journal.Create, Lifecycle: journal.Disposable,
		DesiredHash: journal.Hash([]byte("desired fixture")), Postcondition: journal.Hash([]byte("native fixture")),
	}
	marker := recordFixtureObservation(t, store, req, nativeUUID)
	return policy.Binding{
		Project: key.Project, Instance: key.Name, ResourceID: marker.Resource, Provider: policy.Doppler,
		Env: map[string]string{"APP_KEY": "FIXTURE_KEY"},
	}
}

func recordFixtureObservation(t *testing.T, store *journal.Journal, req journal.Request, nativeUUID string) journal.Marker {
	t.Helper()
	ctx := t.Context()
	marker, err := store.NextMarker(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	observed := journal.Live{Present: true, Marker: marker, Fingerprint: req.Postcondition, NativeUUID: nativeUUID, Member: req.Member}
	if req.Key.Member != "" {
		observed.Member = req.Key.Member
	}
	if err := store.RecordObserved(ctx, req, marker, observed); err != nil {
		t.Fatal(err)
	}
	return marker
}
