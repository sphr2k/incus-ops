//go:build linux || darwin

package engine

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/resource/typed"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/brokercontrol"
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
	key := manifest.Identity{Kind: manifest.InstanceKind, Project: "example", Name: "workload"}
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
	q := workQueue{apply: true, store: store, st: current, stager: launchRecoveryFixture{store: store, intent: pending.ID}, launch: &boundLauncher{epoch: epoch}}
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

type stagingRecorder struct {
	staged int
}

func (s *stagingRecorder) StageInstance(context.Context, manifest.Instance, journal.Revision) error {
	s.staged++
	return nil
}

func (s *stagingRecorder) RecoverDeclaredWorkload(context.Context, manifest.Identity, journal.Revision) (journal.Entry, error) {
	return journal.Entry{}, nil
}

func TestReconcileBoundRecoversMissingInstanceAfterRevocation(t *testing.T) {
	ctx := t.Context()
	store, err := journal.Initialize(ctx, filepath.Join(t.TempDir(), "journal.db"), journal.Binding{
		Controller: uuid.New(), Server: uuid.New(), Source: uuid.New(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	key := manifest.Identity{Kind: manifest.InstanceKind, Project: "example", Name: "agy-gateway"}
	rev, err := store.ActivateSnapshotWithBindings(ctx, journal.Revision{}, strings.Repeat("a", 40), 1, []manifest.Identity{key})
	if err != nil {
		t.Fatal(err)
	}
	create, err := store.Prepare(ctx, journal.Request{
		Key: key, Revision: rev, Action: journal.Create, Lifecycle: journal.Disposable,
		DesiredHash: journal.Hash([]byte("desired")), Postcondition: journal.Hash([]byte("created")),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Submit(ctx, key, create.ID, func(context.Context, journal.Intent) (uuid.UUID, error) { return uuid.New(), nil }); err != nil {
		t.Fatal(err)
	}
	if err := store.Verify(ctx, key, create.ID, create.Marker, create.Postcondition); err != nil {
		t.Fatal(err)
	}
	if err := store.Commit(ctx, key, create.ID); err != nil {
		t.Fatal(err)
	}

	epoch := uuid.New()
	oldGrant := policy.Binding{
		ResourceID: create.Marker.Resource, Project: key.Project, Instance: key.Name,
		Provider: policy.Doppler, Env: map[string]string{"APP_KEY": "VALUE"},
	}
	firstPub, err := store.PreparePolicy(ctx, rev, epoch, []policy.Binding{oldGrant})
	if err != nil {
		t.Fatal(err)
	}
	firstSnap, err := policy.DecodeBundle(firstPub.Data)
	if err != nil || len(firstSnap.Bundle.Bindings) != 1 {
		t.Fatalf("unexpected initial bundle: %v", err)
	}
	oldBindingID := firstSnap.Bundle.Bindings[0].ID
	launch := journal.Launch{
		BindingID: oldBindingID, ResourceID: create.Marker.Resource, Generation: firstPub.Revision.Generation,
		Contract: journal.Hash([]byte("fixture contract")), Origin: journal.Hash([]byte("fixture source")),
	}
	if err := store.RecordLaunch(ctx, key, rev, firstPub.Revision, launch); err != nil {
		t.Fatal(err)
	}

	// Out-of-band deletion in Incus: BrokerPolicyController removes the missing instance's grant.
	session := uuid.New()
	hub := brokercontrol.NewStatusHub(session)
	rpc := startTestBrokerControl(t, testControlDir(t), testBrokerControl{hub: hub})
	now := time.Now()
	hub.Publish(session, firstPub.Revision, policy.Ack{Version: policy.Version, Revision: firstPub.Revision, Ready: []string{oldBindingID}, RefreshedAt: now}, policy.RefreshReport{}, nil, now)

	n := node{key: key, instance: &manifest.Instance{}, binding: &manifest.InstanceBinding{
		Provider: policy.Doppler, Env: map[string]string{"APP_KEY": "VALUE"},
	}}
	st := state.WrapCore(inmem.NewState())
	snap := sourceSpec{Revision: rev, Fresh: true, graph: &graph{nodes: map[resource.ID]node{nativeID(key): n}}}
	if err := st.Create(ctx, typed.NewResource[sourceSpec, sourceExtension](metadata(sourceType, sourceID), snap)); err != nil {
		t.Fatal(err)
	}
	scope := observation(key).Scope
	if err := st.Create(ctx, observer.NewCoverage(observer.CoverageSpec{Scope: scope, Connected: true, Complete: true})); err != nil {
		t.Fatal(err)
	}

	recorder := &stagingRecorder{}
	q := workQueue{
		apply: true, store: store, st: st, stager: recorder,
		launch: &boundLauncher{
			rpc: rpc, epoch: epoch,
			instanceMissing: func(context.Context, string) (bool, error) { return true, nil },
		},
	}

	// Before the old binding is revoked on the broker, reset must wait in errBinding (no duplicate grant).
	if err := q.reconcileBound(ctx, n, rev); !errors.Is(err, errBinding) {
		t.Fatalf("expected errBinding while old binding is still active, got %v", err)
	}
	if recorder.staged != 0 {
		t.Fatal("staged missing instance before old binding was revoked")
	}

	// BrokerPolicyController publishes empty policy (revoking oldBindingID) and broker acknowledges it.
	revokedPub, err := store.PreparePolicy(ctx, rev, epoch, nil)
	if err != nil {
		t.Fatal(err)
	}
	hub.Publish(session, revokedPub.Revision, policy.Ack{Version: policy.Version, Revision: revokedPub.Revision, Ready: []string{}, RefreshedAt: time.Now()}, policy.RefreshReport{}, nil, time.Now())

	// Now reconcileBound resets the dead Applied/Launch records and calls StageInstance to recreate the held instance.
	if err := q.reconcileBound(ctx, n, rev); !errors.Is(err, errBinding) {
		t.Fatalf("expected errBinding after staging (waiting for new grant), got %v", err)
	}
	if recorder.staged != 1 {
		t.Fatalf("expected StageInstance to be called once to recreate missing instance, got %d", recorder.staged)
	}
	entry, err := store.Get(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	if entry.Applied != nil || entry.Launch != nil || entry.Started || entry.StartAttempts != 0 || !entry.LastStart.IsZero() {
		t.Fatalf("expected dead Applied/Launch and power history to be cleared, got %+v", entry)
	}

	// Persistent roots must NEVER be automatically replaced when missing in Incus.
	pKey := manifest.Identity{Kind: manifest.InstanceKind, Project: "example", Name: "persistent-db"}
	pRev, err := store.ActivateSnapshotWithBindings(ctx, rev, strings.Repeat("b", 40), 1, []manifest.Identity{pKey})
	if err != nil {
		t.Fatal(err)
	}
	pCreate, err := store.Prepare(ctx, journal.Request{
		Key: pKey, Revision: pRev, Action: journal.Create, Lifecycle: journal.Persistent,
		DesiredHash: journal.Hash([]byte("desired-p")), Postcondition: journal.Hash([]byte("created-p")),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Submit(ctx, pKey, pCreate.ID, func(context.Context, journal.Intent) (uuid.UUID, error) { return uuid.New(), nil }); err != nil {
		t.Fatal(err)
	}
	if err := store.Verify(ctx, pKey, pCreate.ID, pCreate.Marker, pCreate.Postcondition); err != nil {
		t.Fatal(err)
	}
	if err := store.Commit(ctx, pKey, pCreate.ID); err != nil {
		t.Fatal(err)
	}
	pGrant := policy.Binding{
		ResourceID: pCreate.Marker.Resource, Project: pKey.Project, Instance: pKey.Name,
		Provider: policy.Doppler, Env: map[string]string{"DB_KEY": "VALUE"},
	}
	pPub, err := store.PreparePolicy(ctx, pRev, epoch, []policy.Binding{pGrant})
	if err != nil {
		t.Fatal(err)
	}
	pSnap, err := policy.DecodeBundle(pPub.Data)
	if err != nil || len(pSnap.Bundle.Bindings) != 1 {
		t.Fatalf("unexpected persistent bundle: %v", err)
	}
	pLaunch := journal.Launch{
		BindingID: pSnap.Bundle.Bindings[0].ID, ResourceID: pCreate.Marker.Resource, Generation: pPub.Revision.Generation,
		Contract: journal.Hash([]byte("c-p")), Origin: journal.Hash([]byte("o-p")),
	}
	if err := store.RecordLaunch(ctx, pKey, pRev, pPub.Revision, pLaunch); err != nil {
		t.Fatal(err)
	}
	pRevoked, err := store.PreparePolicy(ctx, pRev, epoch, nil)
	if err != nil {
		t.Fatal(err)
	}
	hub.Publish(session, pRevoked.Revision, policy.Ack{Version: policy.Version, Revision: pRevoked.Revision, Ready: []string{}, RefreshedAt: time.Now()}, policy.RefreshReport{}, nil, time.Now())
	pNode := node{key: pKey, instance: &manifest.Instance{}, binding: &manifest.InstanceBinding{
		Provider: policy.Doppler, Env: map[string]string{"DB_KEY": "VALUE"},
	}}
	if err := q.reconcileBound(ctx, pNode, pRev); !errors.Is(err, journal.ErrOwnership) {
		t.Fatalf("missing Persistent root must fail with ErrOwnership, got %v", err)
	}
}
