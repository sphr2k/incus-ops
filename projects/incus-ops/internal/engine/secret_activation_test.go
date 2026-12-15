package engine

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/policy"
	"github.com/sphr2k/incus-ops/internal/reconcile"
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
	runStart := now.Add(-time.Minute)
	if !liveRecoveryCurrent(result, runStart, now) {
		t.Fatal("current Live recovery was rejected")
	}
	if liveRecoveryCurrent(result, now, now) {
		t.Fatal("Live evidence predating the running incarnation was accepted")
	}
	if liveRecoveryCurrent(result, time.Time{}, now) {
		t.Fatal("Live evidence was accepted without a native run")
	}
	result.Restart = true
	if liveRecoveryCurrent(result, runStart, now) {
		t.Fatal("a mixed change without startup evidence was accepted as Live recovery")
	}
}

// A lost receipt makes the run eligible once. Every further recovery or failed
// start waits longer than the previous one, and a confirmed startup resets it.
func TestUncertainStartupDoesNotRetryAfterOneRecovery(t *testing.T) {
	now := time.Now()
	instance := &api.Instance{StatusCode: api.Running, LastUsedAt: now.Add(-policy.StartupWindow)}
	unconfirmed := policy.RefreshResult{State: policy.RefreshUnconfirmed}
	if recoveryEligible(now.Add(-time.Second), instance, unconfirmed, time.Time{}) {
		t.Fatal("lost receipt recovery bypassed the startup window")
	}
	if !recoveryEligible(now, instance, unconfirmed, time.Time{}) {
		t.Fatal("lost receipt did not become eligible for recovery")
	}
	pacer := &reconcile.StartPacer{}
	pacer.Arm(now)
	if pacer.Admit(now.Add(policy.StartupWindow - time.Second)) {
		t.Fatal("recovery was admitted before the first wait")
	}
	if !pacer.Admit(now.Add(policy.StartupWindow)) {
		t.Fatal("first wait did not end after the startup window")
	}
	second := now.Add(policy.StartupWindow)
	pacer.Arm(second)
	if pacer.Admit(second.Add(2*policy.StartupWindow - time.Second)) {
		t.Fatal("second recovery was not paced longer than the first")
	}
	if !pacer.Admit(second.Add(2 * policy.StartupWindow)) {
		t.Fatal("second wait did not double")
	}
	pacer.Confirm()
	if !pacer.Admit(second) {
		t.Fatal("a confirmed startup did not reset the pacing")
	}
}

// A broker session that the reconciler has just observed delays the recovery
// of runs that started earlier, so that the new session can confirm them.
func TestBrokerSessionStartDelaysRecovery(t *testing.T) {
	now := time.Now()
	instance := &api.Instance{StatusCode: api.Running, LastUsedAt: now.Add(-time.Hour)}
	unconfirmed := policy.RefreshResult{State: policy.RefreshUnconfirmed}
	sessionSince := now.Add(-time.Second)
	if recoveryEligible(now, instance, unconfirmed, sessionSince) {
		t.Fatal("a new broker session was recovered before its startup window")
	}
	if !recoveryEligible(now.Add(policy.StartupWindow), instance, unconfirmed, sessionSince) {
		t.Fatal("a new broker session never became eligible")
	}
}

// A→B→C with a return to A: the rotation to B restarted the workload and armed
// B, which never confirmed. A's receipt predates that run and proves nothing
// about it, so the run is eligible for one recovery, and only its own
// confirmed startup ends that.
func TestRotationWithUnconfirmedRunRecovers(t *testing.T) {
	now := time.Now()
	runB := now.Add(-3 * policy.StartupWindow)
	instance := &api.Instance{StatusCode: api.Running, LastUsedAt: runB}
	confirmedA := policy.RefreshResult{Startup: uuid.New(), State: policy.RefreshUnchanged,
		StartupConfirmedAt: now.Add(-time.Hour)}
	if startupCorroborated(instance, confirmedA, now) {
		t.Fatal("the receipt of A corroborated the run of B")
	}
	if !recoveryEligible(now, instance, confirmedA, time.Time{}) {
		t.Fatal("a run of B without confirmation was not recovered after A returned")
	}
	confirmedB := policy.RefreshResult{Startup: uuid.New(), State: policy.RefreshUnchanged,
		StartupConfirmedAt: runB.Add(time.Second)}
	if !startupCorroborated(instance, confirmedB, now) || recoveryEligible(now, instance, confirmedB, time.Time{}) {
		t.Fatal("a confirmed startup of the current run still needed recovery")
	}
	unavailable := policy.RefreshResult{State: policy.RefreshUnavailable}
	if recoveryEligible(now, instance, unavailable, time.Time{}) {
		t.Fatal("a provider outage authorized a recovery restart")
	}
}
