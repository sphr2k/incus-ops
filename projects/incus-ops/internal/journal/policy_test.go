package journal

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
)

func TestPolicyPublicationSurvivesRestartAndRotatesBindingIDs(t *testing.T) {
	ctx := t.Context()
	j, path, source := newJournal(t)
	epoch := uuid.New()
	source, err := j.ActivateSnapshotWithBindings(ctx, source, source.Commit, 1, []manifest.Identity{testKey})
	if err != nil {
		t.Fatal(err)
	}
	intent := prepare(t, j, request(source, Create))
	if err := j.Submit(ctx, testKey, intent.ID, func(context.Context, Intent) (uuid.UUID, error) {
		return operationID, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := j.Verify(ctx, testKey, intent.ID, intent.Marker, intent.Postcondition); err != nil {
		t.Fatal(err)
	}
	if err := j.Commit(ctx, testKey, intent.ID); err != nil {
		t.Fatal(err)
	}
	grant := policy.Binding{
		Project: testKey.Project, Instance: testKey.Name, ResourceID: intent.Marker.Resource,
		Provider: policy.Doppler, Env: map[string]string{"APP_KEY": "FIXTURE_ONE"},
	}
	prepare := func(j *Journal, source Revision, granted ...policy.Binding) PolicyPublication {
		t.Helper()
		pub, err := j.PreparePolicy(ctx, source, epoch, granted)
		if err != nil {
			t.Fatal(err)
		}
		return pub
	}
	bindingID := func(pub PolicyPublication) string {
		t.Helper()
		snapshot, err := policy.DecodeBundle(pub.Data)
		if err != nil || len(snapshot.Bundle.Bindings) != 1 {
			t.Fatalf("expected one verified grant: %v", err)
		}
		return snapshot.Bundle.Bindings[0].ID
	}
	before := prepare(j, source, grant)
	oldID := bindingID(before)
	if !policy.ValidBindingID(oldID) || before.Revision.Generation != 1 {
		t.Fatal("first policy lacks a generation or opaque binding ID")
	}
	launch := Launch{ResourceID: grant.ResourceID, BindingID: oldID, Generation: before.Revision.Generation,
		Contract: Hash([]byte("fixture contract")), Origin: Hash([]byte("fixture origin"))}
	invalid := launch
	invalid.ResourceID = uuid.New()
	if err := j.RecordLaunch(ctx, testKey, source, before.Revision, invalid); !errors.Is(err, ErrOwnership) {
		t.Fatal("unowned incarnation could record a launch")
	}
	if err := j.RecordLaunch(ctx, testKey, source, before.Revision, launch); err != nil {
		t.Fatal(err)
	}
	update := request(source, Update)
	update.Live = Live{Present: true, Marker: intent.Marker, Fingerprint: Hash([]byte("native etag"))}
	pending, err := j.Prepare(ctx, update)
	if err != nil {
		t.Fatal(err)
	}
	if during := prepare(j, source, grant); during.Revision != before.Revision || bindingID(during) != oldID {
		t.Fatal("an in-place operation revoked an unchanged binding")
	}
	if err := j.AbandonPrepared(ctx, testKey, pending.ID); err != nil {
		t.Fatal(err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(ctx, path, testBinding)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()

	restored, err := reopened.PreparedPolicy(ctx, epoch)
	if err != nil || restored.Revision != before.Revision || !bytes.Equal(restored.Data, before.Data) {
		t.Fatal("failed to restore the unsent exact policy")
	}
	if entry := readEntry(t, reopened); entry.Launch == nil || *entry.Launch != launch {
		t.Fatal("the journal lost the launch contract identity across restart")
	}
	if err := reopened.PublishPreparedPolicy(ctx, restored, func(pub PolicyPublication) error {
		if !bytes.Equal(pub.Data, before.Data) {
			t.Fatal("restored publication changed")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	unchanged := prepare(reopened, source, grant)
	if unchanged.Revision != restored.Revision || bindingID(unchanged) != oldID {
		t.Fatal("same policy changed identity on replay")
	}
	if _, err := reopened.PreparedPolicy(ctx, uuid.New()); !errors.Is(err, ErrPolicyEpoch) {
		t.Fatal("restored journal accepted a different epoch")
	}
	grant.Env["APP_KEY"] = "FIXTURE_TWO"
	rotated := prepare(reopened, source, grant)
	if rotated.Revision.Generation != 2 || bindingID(rotated) == oldID {
		t.Fatal("changed mapping reused its binding ID")
	}
	if err := reopened.RecordLaunch(ctx, testKey, source, before.Revision, launch); !errors.Is(err, ErrStale) {
		t.Fatal("an obsolete publication could record a launch")
	}
	if err := reopened.RecordLaunch(ctx, testKey, source, rotated.Revision, launch); !errors.Is(err, ErrOwnership) {
		t.Fatal("a rotated binding still authorized the old launch")
	}
	grant.Files = map[string]string{policy.SecretDirectory + "/config": "FIXTURE_FILE"}
	withFile := prepare(reopened, source, grant)
	if bindingID(withFile) == bindingID(rotated) {
		t.Fatal("changed file grant reused its binding ID")
	}
	rotated = withFile
	next, err := reopened.ActivateSnapshot(ctx, source, strings.Repeat("c", 40), 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := reopened.PublishPreparedPolicy(ctx, rotated, func(PolicyPublication) error {
		t.Error("stale policy reached the outbox writer")
		return nil
	}); !errors.Is(err, ErrStale) {
		t.Fatalf("old source granted publication: %v", err)
	}
	if gone := prepare(reopened, next); gone.Revision.Generation != rotated.Revision.Generation+1 {
		t.Fatal("revocation did not advance policy")
	}
	bound, err := reopened.BoundInstance(ctx, testKey)
	if err != nil || !bound {
		t.Fatal("removing a binding reopened ordinary power operations")
	}
	if latest := prepare(reopened, next, grant); bindingID(latest) == bindingID(rotated) {
		t.Fatal("a removed binding ID was reused")
	}
}

func TestRefreshClaimDurableSingleConsumption(t *testing.T) {
	ctx := t.Context()
	j, path, source := newJournal(t)
	source, err := j.ActivateSnapshotWithBindings(ctx, source, source.Commit, 1, []manifest.Identity{testKey})
	if err != nil {
		t.Fatal(err)
	}
	intent := prepare(t, j, request(source, Create))
	if err := j.Submit(ctx, testKey, intent.ID, func(context.Context, Intent) (uuid.UUID, error) { return operationID, nil }); err != nil {
		t.Fatal(err)
	}
	if err := j.Verify(ctx, testKey, intent.ID, intent.Marker, intent.Postcondition); err != nil {
		t.Fatal(err)
	}
	if err := j.Commit(ctx, testKey, intent.ID); err != nil {
		t.Fatal(err)
	}
	epoch := uuid.New()
	pub, err := j.PreparePolicy(ctx, source, epoch, []policy.Binding{{Project: testKey.Project, Instance: testKey.Name, ResourceID: intent.Marker.Resource, Provider: policy.Doppler, Env: map[string]string{"APP_KEY": "FIXTURE_ONE"}, RefreshInterval: time.Minute}})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := policy.DecodeBundle(pub.Data)
	if err != nil {
		t.Fatal(err)
	}
	id := snapshot.Bundle.Bindings[0].ID
	session, startup, event := uuid.New(), uuid.New(), uuid.New()
	claim, err := j.PrepareRefreshClaim(ctx, source, id, pub.Revision, session, startup, event, policy.ActivationRestart)
	if err != nil {
		t.Fatal(err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	j, err = Open(ctx, path, testBinding)
	if err != nil {
		t.Fatal(err)
	}
	retry, err := j.PrepareRefreshClaim(ctx, source, id, pub.Revision, session, startup, event, policy.ActivationRestart)
	if err != nil || retry != claim {
		t.Fatalf("claim not recovered: %v", err)
	}
	if ok, err := j.ConsumeRefreshClaim(ctx, source, id, claim); err != nil || !ok {
		t.Fatalf("claim not consumed: %v", err)
	}
	if ok, err := j.ConsumeRefreshClaim(ctx, source, id, claim); err != nil || ok {
		t.Fatalf("claim consumed twice: %v", err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	j, err = Open(ctx, path, testBinding)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = j.Close() }()
	retry, err = j.PrepareRefreshClaim(ctx, source, id, pub.Revision, session, startup, event, policy.ActivationRestart)
	if err != nil || !retry.Consumed || retry.ID != claim.ID {
		t.Fatalf("consumption not recovered: %v", err)
	}
}

func TestSettleAbsentBoundIntentRequiresCurrentRevocation(t *testing.T) {
	ctx := t.Context()
	j, path, old := newJournal(t)
	epoch := uuid.New()
	old, err := j.ActivateSnapshotWithBindings(ctx, old, old.Commit, 1, []manifest.Identity{testKey})
	if err != nil {
		t.Fatal(err)
	}
	created := prepare(t, j, request(old, Create))
	if err := j.Submit(ctx, testKey, created.ID, func(context.Context, Intent) (uuid.UUID, error) {
		return operationID, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := j.Verify(ctx, testKey, created.ID, created.Marker, created.Postcondition); err != nil {
		t.Fatal(err)
	}
	if err := j.Commit(ctx, testKey, created.ID); err != nil {
		t.Fatal(err)
	}
	grant := policy.Binding{
		Project: testKey.Project, Instance: testKey.Name, ResourceID: created.Marker.Resource,
		Provider: policy.Doppler, Env: map[string]string{"APP_KEY": "FIXTURE_ONE"},
	}
	publication := func(rev Revision, grants ...policy.Binding) PolicyPublication {
		t.Helper()
		pub, err := j.PreparePolicy(ctx, rev, epoch, grants)
		if err != nil {
			t.Fatal(err)
		}
		return pub
	}
	initial := publication(old, grant)
	snapshot, err := policy.DecodeBundle(initial.Data)
	if err != nil || len(snapshot.Bundle.Bindings) != 1 {
		t.Fatalf("expected the initial grant: %v", err)
	}
	launch := Launch{ResourceID: grant.ResourceID, BindingID: snapshot.Bundle.Bindings[0].ID,
		Generation: initial.Revision.Generation, Contract: Hash([]byte("contract")), Origin: Hash([]byte("origin"))}
	if err := j.RecordLaunch(ctx, testKey, old, initial.Revision, launch); err != nil {
		t.Fatal(err)
	}
	update := request(old, Update)
	update.Live = Live{Present: true, Marker: created.Marker, Fingerprint: Hash([]byte("etag"))}
	intent := prepare(t, j, update)
	if err := j.Submit(ctx, testKey, intent.ID, func(context.Context, Intent) (uuid.UUID, error) {
		return uuid.Nil, errors.New("fixture response lost")
	}); !errors.Is(err, ErrUncertain) {
		t.Fatalf("expected uncertain operation: %v", err)
	}
	active, err := j.Activate(ctx, old, strings.Repeat("b", 40))
	if err != nil {
		t.Fatal(err)
	}
	expected := readEntry(t, j)
	retainedGrant := publication(active, grant)
	ack := policy.Ack{Version: policy.Version, Revision: retainedGrant.Revision, Ready: []string{}, RefreshedAt: time.Now()}
	if err := j.SettleAbsent(ctx, expected, active, ack, time.Minute); !errors.Is(err, ErrPending) {
		t.Fatalf("active grant allowed settlement: %v", err)
	}
	revoked := publication(active)
	if err := j.SettleAbsent(ctx, expected, active, ack, time.Minute); !errors.Is(err, ErrPending) {
		t.Fatalf("old policy ACK allowed settlement: %v", err)
	}
	ack.Revision = revoked.Revision
	ack.RefreshedAt = time.Now().Add(-2 * time.Minute)
	if err := j.SettleAbsent(ctx, expected, active, ack, time.Minute); !errors.Is(err, ErrPending) {
		t.Fatalf("stale broker ACK allowed settlement: %v", err)
	}
	ack.RefreshedAt = time.Now()
	ack.Ready = []string{launch.BindingID}
	if err := j.SettleAbsent(ctx, expected, active, ack, time.Minute); !errors.Is(err, ErrPending) {
		t.Fatalf("ready launch in broker ACK allowed settlement: %v", err)
	}
	ack.Ready = []string{}
	if err := j.SettleAbsent(ctx, expected, active, ack, time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(ctx, path, testBinding)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	entry := readEntry(t, reopened)
	if entry.Pending != nil || entry.Launch == nil || *entry.Launch != launch || entry.Applied == nil ||
		!entry.Applied.Retained || len(entry.RetiredIntents) != 1 || entry.RetiredIntents[0].IntentID != intent.ID {
		t.Fatal("terminal history and launch identity did not survive reopen")
	}
}
