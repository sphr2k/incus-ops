//go:build linux || darwin

package engine

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/brokercontrol"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/observer"
	"github.com/sphr2k/incus-ops/internal/policy"
	"github.com/sphr2k/incus-ops/internal/reconcile"
)

func TestReconcileBoundRecoversMissingInstanceAfterRevocation(t *testing.T) {
	for _, launched := range []bool{false, true} {
		name := "staged with grant"
		if launched {
			name = "launched with interrupted power"
		}
		t.Run(name, func(t *testing.T) {
			testMissingBoundRecovery(t, launched)
		})
	}
}

func testMissingBoundRecovery(t *testing.T, launched bool) {
	ctx := t.Context()
	key := instanceKey("workload")
	f := newFakeMembers(t, true)
	c := newClusterQueue(t, f, []string{key.Name}, ociInstanceDoc(key.Name, "node-a"))
	q, store, rev := c.queue, c.store, c.active.Revision
	n := c.active.graph.nodes[nativeID(key)]
	n.binding.Env = map[string]string{"APP_KEY": "FIXTURE_KEY"}
	c.publish(t)

	if err := q.reconcileBound(ctx, n, rev); !errors.Is(err, errBinding) {
		t.Fatalf("stage initially held workload: %v", err)
	}
	before, err := store.Get(ctx, key)
	if err != nil || before.Applied == nil || before.Applied.Lifecycle != journal.Persistent || before.Applied.NativeUUID == "" {
		t.Fatalf("expected a persistent incarnation with native identity: %+v, %v", before.Applied, err)
	}

	epoch, session := uuid.New(), uuid.New()
	hub := brokercontrol.NewStatusHub(session)
	rpc := startTestBrokerControl(t, testControlDir(t), testBrokerControl{hub: hub})
	member := uuid.MustParse(before.Applied.Member)
	q.launch = &boundLauncher{member: member, native: q.native, rpc: rpc, epoch: epoch}
	grant := policy.Binding{
		Project: key.Project, Instance: key.Name, ResourceID: before.Applied.Marker.Resource, Provider: policy.Doppler,
		Env: n.binding.Env,
	}
	publish := func(grants ...policy.Binding) (journal.PolicyPublication, string) {
		t.Helper()
		pub, err := store.PrepareMemberPolicy(ctx, rev, member, epoch, grants)
		if err != nil {
			t.Fatal(err)
		}
		snapshot, err := policy.DecodeBundle(pub.Data)
		if err != nil || len(snapshot.Bundle.Bindings) != len(grants) {
			t.Fatalf("unexpected bundle: %v", err)
		}
		if len(grants) == 1 {
			return pub, snapshot.Bundle.Bindings[0].ID
		}
		return pub, ""
	}
	ack := func(pub journal.PolicyPublication, ready ...string) {
		now := time.Now()
		hub.Publish(session, pub.Revision, policy.Ack{
			Version: policy.Version, Revision: pub.Revision, Ready: append([]string{}, ready...), RefreshedAt: now,
		}, policy.RefreshReport{}, nil, now)
	}
	old, oldID := publish(grant)
	ack(old, oldID)
	var pending journal.Intent
	if launched {
		if err := store.RecordLaunch(ctx, key, rev, old.Revision, journal.Launch{
			ResourceID: grant.ResourceID, BindingID: oldID, Generation: old.Revision.Generation,
			Contract: journal.Hash([]byte("fixture contract")), Origin: journal.Hash([]byte("fixture origin")),
		}); err != nil {
			t.Fatal(err)
		}
		pending, err = store.Prepare(ctx, journal.Request{
			Key: key, Member: before.Applied.Member, Revision: rev, Action: journal.Power, PowerTarget: "Running",
			Lifecycle: before.Applied.Lifecycle, RootSource: before.Applied.RootSource, DesiredHash: before.Applied.Marker.Desired,
			Live:          journal.Live{Present: true, Marker: before.Applied.Marker, NativeUUID: before.Applied.NativeUUID, Fingerprint: journal.Hash([]byte("fixture etag"))},
			Postcondition: journal.Hash([]byte("fixture start")),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Submit(ctx, key, pending.ID, func(_ context.Context, _ journal.Intent) (uuid.UUID, error) {
			return uuid.New(), nil
		}); err != nil {
			t.Fatal(err)
		}
	}

	held := func(want error) {
		t.Helper()
		if err := q.reconcileBound(ctx, n, rev); err == nil || (want != nil && !errors.Is(err, want)) {
			t.Fatalf("expected recovery to hold (%v), got %v", want, err)
		}
		entry, err := store.Get(ctx, key)
		if err != nil || entry.Applied == nil || entry.Applied.ID != before.Applied.ID ||
			(launched && (entry.Pending == nil || entry.Pending.ID != pending.ID || entry.Launch == nil)) {
			t.Fatalf("lost journal ownership while held: %+v, %v", entry, err)
		}
		if posts := f.served(isPost("/1.0/instances")); len(posts) != 1 {
			t.Fatalf("unexpected create while held: %v", posts)
		}
	}

	// A rename keeps the native UUID. A copy can still claim the tracking ID.
	f.mu.Lock()
	original := f.instances[key.Name]
	delete(f.instances, key.Name)
	original.Name = "renamed"
	f.instances[original.Name] = original
	f.mu.Unlock()
	held(journal.ErrOwnership)
	f.mu.Lock()
	delete(f.instances, "renamed")
	original.Name = "copied"
	original.Config["volatile.uuid"] = uuid.NewString()
	f.instances[original.Name] = original
	f.mu.Unlock()
	held(journal.ErrOwnership)
	f.mu.Lock()
	delete(f.instances, "copied")
	f.mu.Unlock()

	// A disappearance between the engine read and StageInstance must
	// not let generic replanning discard a still-granted incarnation.
	incumbent, err := store.Get(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ReplanWorkload(ctx, incumbent, rev, true, "", ""); !errors.Is(err, journal.ErrOwnership) {
		t.Fatalf("generic recovery bypassed the broker before revocation: %v", err)
	}
	held(errBinding)
	revoked, _ := publish()
	held(errBinding) // The broker still reports the old policy.
	ack(revoked, oldID)
	held(errBinding) // The current policy must also exclude the old ID in its ACK.
	ack(revoked)
	// A malformed project-wide inventory cannot establish absence.
	f.mu.Lock()
	original.Project = "other-project"
	f.instances[original.Name] = original
	f.mu.Unlock()
	held(nil)
	f.mu.Lock()
	delete(f.instances, original.Name)
	f.mu.Unlock()

	c.active.Fresh = false
	c.publish(t)
	held(reconcile.ErrGuard)
	c.active.Fresh = true
	c.publish(t)

	f.mu.Lock()
	f.operations = `{"running":[{"id":"00000000-0000-4000-8000-000000000001","status_code":103}]}`
	f.mu.Unlock()
	held(reconcile.ErrRecovery)
	f.mu.Lock()
	f.operations = "{}"
	f.mu.Unlock()

	scope := n.observation().Scope
	coverage := observer.NewCoverage(observer.CoverageSpec{Scope: scope, Connected: false, Complete: false})
	current, err := c.st.Get(ctx, coverage.Metadata())
	if err != nil {
		t.Fatal(err)
	}
	coverage.Metadata().SetVersion(current.Metadata().Version())
	if err := c.st.Update(ctx, coverage); err != nil {
		t.Fatal(err)
	}
	held(reconcile.ErrGuard)
	coverage = observer.NewCoverage(observer.CoverageSpec{Scope: scope, Connected: true, Complete: true})
	current, err = c.st.Get(ctx, coverage.Metadata())
	if err != nil {
		t.Fatal(err)
	}
	coverage.Metadata().SetVersion(current.Metadata().Version())
	if err := c.st.Update(ctx, coverage); err != nil {
		t.Fatal(err)
	}

	f.set("node-a", "config", map[string]string{"user.incus-ops.enrollment": uuid.NewString()})
	held(errMemberRejected)
	f.set("node-a", "config", map[string]string{"user.incus-ops.enrollment": before.Applied.Member})
	// A cached desired declaration still authorizes self-healing.
	c.active.Fresh, c.active.cached, c.active.Reason = false, true, "source_unverified"
	c.publish(t)
	if err := q.reconcileBound(ctx, n, rev); !errors.Is(err, errBinding) {
		t.Fatalf("replacement should be held for its own grant: %v", err)
	}
	after, err := store.Get(ctx, key)
	if err != nil || after.Applied == nil || after.Applied.Lifecycle != journal.Persistent ||
		after.Applied.Marker.Resource == grant.ResourceID || after.Applied.NativeUUID == before.Applied.NativeUUID ||
		after.Launch != nil || after.Pending != nil || after.Started || after.StartAttempts != 0 {
		t.Fatalf("expected a new persistent incarnation, held without a stale launch: %+v, %v", after, err)
	}
	if launched && (len(after.RetiredIntents) != 1 || after.RetiredIntents[0].IntentID != pending.ID) {
		t.Fatalf("interrupted operation was not archived: %+v", after.RetiredIntents)
	}
	if posts := f.served(isPost("/1.0/instances")); len(posts) != 2 || posts[1].target != "node-a" {
		t.Fatalf("expected just one replacement on its own member: %v", posts)
	}
	replayed, err := store.PrepareMemberPolicy(ctx, rev, member, epoch, []policy.Binding{grant})
	if err != nil || replayed.Revision != revoked.Revision {
		t.Fatalf("stale policy input changed the revoked publication: %v", err)
	}
	grant.ResourceID = after.Applied.Marker.Resource
	fresh, freshID := publish(grant)
	ack(fresh, freshID)
	if got, _, err := q.readyGrant(ctx, q.launch, n, rev); err != nil || got.ID != freshID || got.ID == oldID {
		t.Fatalf("replacement grant failed to become ready: %v", err)
	}
}
