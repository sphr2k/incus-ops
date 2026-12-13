package engine

import (
	"testing"
	"time"

	"github.com/sphr2k/incus-ops/internal/deploymentstatus"
)

func TestMemberBrokerConditionIsVerifiedOnlyWhenReadyOnThePinnedRelease(t *testing.T) {
	now := time.Now()
	ready := memberBrokerStatus{Ready: true, Reason: memberBrokerReady, Release: "r", ObservedAt: now.Add(-time.Second)}
	if got := memberBrokerCondition("oci", ready, now); got.State != deploymentstatus.Verified || got.Member != "oci" {
		t.Fatalf("ready broker: %+v", got)
	}
	ready.ObservedAt = now.Add(-time.Minute)
	if got := memberBrokerCondition("oci", ready, now); got.State != deploymentstatus.Pending || got.Reason != "member_broker_status_stale" {
		t.Fatalf("broker whose last round is old: %+v", got)
	}
	rejected := memberBrokerStatus{ObservedAt: now, Reason: "policy_waiting_for_ack", AckFailure: "status_from_future", ClockAheadMS: 500}
	if got := memberBrokerCondition("oci", rejected, now); got.AckFailure != rejected.AckFailure || got.ClockAheadMS != 500 {
		t.Fatalf("fresh rejection diagnostic missing: %+v", got)
	}
	if got := memberBrokerCondition("oci", rejected, now.Add(time.Minute)); got.AckFailure != "" || got.ClockAheadMS != 0 {
		t.Fatalf("stale rejection diagnostic leaked: %+v", got)
	}
	for name, status := range map[string]memberBrokerStatus{
		"stopped":  {Reason: memberBrokerUnavailable},
		"held":     {Ready: true, Reason: memberBrokerReleaseHeld, ReleaseHeld: true},
		"unacked":  {Launched: true, Reason: "policy_waiting_for_ack"},
		"no round": {},
	} {
		status.ObservedAt = now
		if got := memberBrokerCondition("oci", status, now); got.State != deploymentstatus.Pending || got.Reason == "" {
			t.Fatalf("%s broker: %+v", name, got)
		}
	}
}
