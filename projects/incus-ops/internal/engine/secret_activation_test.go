package engine

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
)

func TestStartupPreparationNeedsCurrentNativeRun(t *testing.T) {
	now := time.Now()
	instance := &api.Instance{StatusCode: api.Running, LastUsedAt: now.Add(-time.Minute)}
	result := policy.RefreshResult{Startup: uuid.New(), StartupConfirmedAt: now.Add(-time.Second)}
	if !startupCorroborated(instance, result, now) {
		t.Fatal("preparation and a later read of this run should corroborate its startup")
	}
	instance.StatusCode = api.Stopped
	if startupCorroborated(instance, result, now) {
		t.Fatal("a pre-exec receipt marked a stopped instance as applied")
	}
	instance.StatusCode = api.Running
	instance.LastUsedAt = now
	if startupCorroborated(instance, result, now) {
		t.Fatal("the previous run's preparation was accepted after restart")
	}
	if startupCorroborated(nil, result, now) {
		t.Fatal("preparation alone was accepted without a native read")
	}
}

func TestLiveRecoveryEvidenceIsCurrentForTheNativeRun(t *testing.T) {
	now := time.Now()
	result := policy.RefreshResult{Startup: uuid.New(), Event: uuid.New(),
		State: policy.RefreshChanged, Live: true, CheckedAt: now.Add(-time.Second),
		Generations: policy.RefreshGenerations{LivePublished: 1}}
	run := journal.SecretRecovery{StartedAt: now.Add(-time.Minute)}
	if !liveRecoveryCurrent(result, run, now) {
		t.Fatal("current Live recovery was rejected")
	}
	run.StartedAt = now
	if liveRecoveryCurrent(result, run, now) {
		t.Fatal("Live evidence predating the running incarnation was accepted")
	}
	run.StartedAt = now.Add(-time.Minute)
	result.Restart = true
	if liveRecoveryCurrent(result, run, now) {
		t.Fatal("a mixed change without startup evidence was accepted as Live recovery")
	}
}

func TestUncertainStartupDoesNotRetryAfterOneRecovery(t *testing.T) {
	now := time.Now()
	run := journal.SecretRecovery{BindingID: "b-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", NativeUUID: uuid.NewString(),
		StartedAt: now.Add(-policy.StartupWindow)}
	unconfirmed := policy.RefreshResult{State: policy.RefreshUnconfirmed}
	entry := journal.Entry{}
	if recoveryDue(now.Add(-time.Second), entry, run, unconfirmed) {
		t.Fatal("lost receipt recovery bypassed the startup window")
	}
	if !recoveryDue(now, entry, run, unconfirmed) {
		t.Fatal("lost receipt did not become eligible for one recovery")
	}
	entry.SecretRecovery = &run
	replacementRun := run
	replacementRun.StartedAt = now
	if recoveryDue(now.Add(2*policy.StartupWindow), entry, replacementRun, unconfirmed) {
		t.Fatal("losing the recovery receipt or broker session permitted another restart")
	}
	liveSettled := policy.RefreshResult{State: policy.RefreshUnchanged, Startup: uuid.New(),
		CheckedAt: now, Generations: policy.RefreshGenerations{LiveApplied: 1, LivePublished: 1}}
	if !recoveryDue(now, journal.Entry{}, run, liveSettled) {
		t.Fatal("a Live write hid the loss of Restart evidence")
	}
	if recoveryDue(now.Add(2*policy.StartupWindow), entry, replacementRun, liveSettled) {
		t.Fatal("a Live write renewed the startup recovery allowance")
	}
}

func TestSecretRecoveryAllowanceSurvivesReconcilerRestart(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "journal")
	identity := journal.Binding{Controller: uuid.New(), Server: uuid.New(), Source: uuid.New()}
	store, err := journal.Initialize(ctx, path, identity)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if store != nil {
			_ = store.Close()
		}
	})
	key := manifest.Identity{Kind: manifest.InstanceKind, Project: "example", Name: "workload"}
	source, err := store.ActivateSnapshotWithBindings(ctx, journal.Revision{}, strings.Repeat("a", 40), 1, []manifest.Identity{key})
	if err != nil {
		t.Fatal(err)
	}
	nativeUUID := uuid.NewString()
	grant := ownedPolicyGrantForUUID(t, store, source, key, nativeUUID)
	grant.RefreshInterval = time.Minute
	publication, err := store.PreparePolicy(ctx, source, uuid.New(), []policy.Binding{grant})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := policy.DecodeBundle(publication.Data)
	if err != nil {
		t.Fatal(err)
	}
	binding := snapshot.Bundle.Bindings[0].ID
	launch := journal.Launch{ResourceID: grant.ResourceID, BindingID: binding, Generation: publication.Revision.Generation,
		Contract: journal.Hash([]byte("fixture contract")), Origin: journal.Hash([]byte("fixture origin"))}
	if err := store.RecordLaunch(ctx, key, source, publication.Revision, launch); err != nil {
		t.Fatal(err)
	}

	run := journal.SecretRecovery{BindingID: binding, NativeUUID: nativeUUID, StartedAt: time.Now().Add(-policy.StartupWindow)}
	record := func(run journal.SecretRecovery, corroborated, want bool) {
		t.Helper()
		got, err := store.ReconcileSecretRecovery(ctx, key, source, publication.Revision, run, corroborated)
		if got != want || err != nil {
			t.Fatalf("recovery admission = %t, %v, want %t", got, err, want)
		}
	}
	record(run, false, true)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = journal.Open(ctx, path, identity)
	if err != nil {
		t.Fatal(err)
	}
	next := run
	next.StartedAt = next.StartedAt.Add(time.Minute)
	record(next, false, false)
	stale := run
	stale.StartedAt = stale.StartedAt.Add(-time.Minute)
	record(stale, true, false)
	record(next, false, false)
	record(next, true, false)
	next.StartedAt = next.StartedAt.Add(time.Minute)
	record(next, false, true)
}
