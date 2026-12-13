//go:build linux || darwin

package engine

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/resource/typed"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/brokercontrol"
	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/observer"
	"github.com/sphr2k/incus-ops/internal/policy"
)

func TestBoundLaunchRequiresExactFreshAcknowledgment(t *testing.T) {
	ctx := t.Context()
	journalStore := newPolicyJournal(t)
	epoch := uuid.New()
	key := manifest.Identity{Kind: manifest.InstanceKind, Project: "example", Name: "workload"}
	revision, err := journalStore.ActivateSnapshotWithBindings(ctx, journal.Revision{}, strings.Repeat("a", 40), 1,
		[]manifest.Identity{key})
	if err != nil {
		t.Fatal(err)
	}
	before := ownedPolicyGrant(t, journalStore, revision, key)
	prepared, err := journalStore.PreparePolicy(ctx, revision, epoch, []policy.Binding{before})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := policy.DecodeBundle(prepared.Data)
	if err != nil || len(snapshot.Bundle.Bindings) != 1 {
		t.Fatal("fixture did not prepare a binding")
	}
	bindingID := snapshot.Bundle.Bindings[0].ID
	session := uuid.New()
	hub := brokercontrol.NewStatusHub(session)
	client := startTestBrokerControl(t, testControlDir(t), testBrokerControl{hub: hub})
	queue := workQueue{store: journalStore, launch: &boundLauncher{rpc: client, epoch: epoch}}
	writeAck := func(ack policy.Ack) {
		hub.Publish(session, ack.Revision, ack, policy.RefreshReport{}, nil, ack.RefreshedAt)
	}
	bound := node{key: key, binding: &manifest.InstanceBinding{
		Provider: policy.Doppler, Env: map[string]string{"APP_KEY": "FIXTURE_KEY"},
	}}
	if _, _, err := queue.readyGrant(ctx, queue.launch, bound, revision); !errors.Is(err, errBinding) {
		t.Fatal("launch allowed without an acknowledgment")
	}
	ack := policy.Ack{Version: policy.Version, Revision: prepared.Revision, Ready: []string{bindingID}, RefreshedAt: time.Now()}
	stale := ack
	stale.RefreshedAt = time.Now().Add(-brokerAckMaxAge - time.Second)
	equivocated := ack
	equivocated.Hash = strings.Repeat("b", 64)
	missing := ack
	missing.Ready = []string{}
	for _, bad := range []policy.Ack{stale, equivocated, missing} {
		writeAck(bad)
		if _, _, err := queue.readyGrant(ctx, queue.launch, bound, revision); !errors.Is(err, errBinding) {
			t.Fatal("launch allowed with the wrong acknowledgment")
		}
	}
	writeAck(ack)
	grant, gotRevision, err := queue.readyGrant(ctx, queue.launch, bound, revision)
	if err != nil || grant.ID != bindingID || gotRevision != prepared.Revision {
		t.Fatal("launch refused despite exact broker acknowledgment")
	}
	bound.binding.Env["APP_KEY"] = "REPLACED_KEY"
	if _, _, err := queue.readyGrant(ctx, queue.launch, bound, revision); !errors.Is(err, errBinding) {
		t.Fatal("launch allowed with an acknowledged obsolete mapping")
	}
}

type launchRecoveryFixture struct {
	store  *journal.Journal
	intent uuid.UUID
}

func (f launchRecoveryFixture) StageInstance(context.Context, manifest.Instance, journal.Revision) error {
	return errors.New("already-launched fixture cannot go through staging")
}

func (f launchRecoveryFixture) RecoverDeclaredWorkload(ctx context.Context, key manifest.Identity, _ journal.Revision) (journal.Entry, error) {
	if err := f.store.Commit(ctx, key, f.intent); err != nil {
		return journal.Entry{}, err
	}
	return f.store.Get(ctx, key)
}

func TestBoundLaunchRecoversOldOperationBeforeChangedGrant(t *testing.T) {
	ctx := t.Context()
	store := newPolicyJournal(t)
	epoch := uuid.New()
	key := manifest.Identity{Kind: manifest.InstanceKind, Project: "lab", Name: "workload"}
	first, err := store.ActivateSnapshotWithBindings(ctx, journal.Revision{}, strings.Repeat("a", 40), 1, []manifest.Identity{key})
	if err != nil {
		t.Fatal(err)
	}
	oldGrant := ownedPolicyGrant(t, store, first, key)
	firstPublication, err := store.PreparePolicy(ctx, first, epoch, []policy.Binding{oldGrant})
	if err != nil {
		t.Fatal(err)
	}
	firstSnapshot, err := policy.DecodeBundle(firstPublication.Data)
	if err != nil || len(firstSnapshot.Bundle.Bindings) != 1 {
		t.Fatal("fixture did not prepare the original binding")
	}
	oldID := firstSnapshot.Bundle.Bindings[0].ID
	if err := store.RecordLaunch(ctx, key, first, firstPublication.Revision, journal.Launch{
		ResourceID: oldGrant.ResourceID, BindingID: oldID, Generation: firstPublication.Revision.Generation,
		Contract: journal.Hash([]byte("fixture contract")), Origin: journal.Hash([]byte("fixture source")),
	}); err != nil {
		t.Fatal(err)
	}
	entry, err := store.Get(ctx, key)
	if err != nil || entry.Applied == nil {
		t.Fatal("fixture missing applied state")
	}
	pending, err := store.Prepare(ctx, journal.Request{
		Key: key, Revision: first, Action: journal.Power, Lifecycle: entry.Applied.Lifecycle, DesiredHash: entry.Applied.Marker.Desired,
		Live:          journal.Live{Present: true, Marker: entry.Applied.Marker, Fingerprint: journal.Hash([]byte("fixture etag"))},
		Postcondition: journal.Hash([]byte("fixture started")),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Submit(ctx, key, pending.ID, func(context.Context, journal.Intent) (uuid.UUID, error) { return uuid.New(), nil }); err != nil {
		t.Fatal(err)
	}
	if err := store.Verify(ctx, key, pending.ID, pending.Marker, pending.Postcondition); err != nil {
		t.Fatal(err)
	}
	second, err := store.ActivateSnapshotWithBindings(ctx, first, strings.Repeat("b", 40), 1, []manifest.Identity{key})
	if err != nil {
		t.Fatal(err)
	}
	n := node{key: key, instance: &manifest.Instance{}, binding: &manifest.InstanceBinding{
		Provider: policy.Doppler, Env: map[string]string{"APP_KEY": "CHANGED_KEY"},
	}}
	current := state.WrapCore(inmem.NewState())
	snapshot := sourceSpec{Revision: second, Fresh: true, graph: &graph{nodes: map[resource.ID]node{nativeID(key): n}}}
	if err := current.Create(ctx, typed.NewResource[sourceSpec, sourceExtension](metadata(sourceType, sourceID), snapshot)); err != nil {
		t.Fatal(err)
	}
	scope := observation(key).Scope
	if err := current.Create(ctx, observer.NewCoverage(observer.CoverageSpec{Scope: scope, Connected: true, Complete: true})); err != nil {
		t.Fatal(err)
	}
	f := newFakeMembers(t, false)
	f.instances[key.Name] = &api.Instance{Name: key.Name, Project: key.Project}
	client, err := incusapi.Connect(ctx, f.config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	writer, err := incusapi.NewWriter(client)
	if err != nil {
		t.Fatal(err)
	}
	q := workQueue{apply: true, store: store, st: current, native: writer, stager: launchRecoveryFixture{store: store, intent: pending.ID}, launch: &boundLauncher{epoch: epoch}}
	if err := q.reconcileBound(ctx, n, second); !errors.Is(err, errBinding) {
		t.Fatalf("changed binding should still wait for acknowledgment: %v", err)
	}
	settled, err := store.Get(ctx, key)
	if err != nil || settled.Pending != nil || settled.Applied == nil || settled.Applied.ID != pending.ID {
		t.Fatalf("new binding prevented verification of the previous operation: %v", err)
	}
	oldGrant.Env["APP_KEY"] = "CHANGED_KEY"
	ready, err := store.PreparePolicy(ctx, second, epoch, []policy.Binding{oldGrant})
	if err != nil {
		t.Fatal(err)
	}
	newSnapshot, err := policy.DecodeBundle(ready.Data)
	if err != nil || len(newSnapshot.Bundle.Bindings) != 1 || newSnapshot.Bundle.Bindings[0].ID == oldID {
		t.Fatal("the changed grant could not be prepared after recovery")
	}
}
