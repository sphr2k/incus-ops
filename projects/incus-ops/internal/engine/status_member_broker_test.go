package engine

import (
	"testing"
	"time"

	"github.com/cosi-project/runtime/pkg/resource/typed"

	"github.com/sphr2k/incus-ops/internal/deploymentstatus"
	"github.com/sphr2k/incus-ops/internal/manifest"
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

func TestMemberBrokerReadbackPreservesUnreportedEnrollment(t *testing.T) {
	st := observedState(t, nil)
	byID := map[string]*memberBroker{
		"node-b": {member: manifest.MemberEnrollment{Name: "node-b"}},
		"node-c": {member: manifest.MemberEnrollment{Name: "node-c"}},
	}
	publisher := statusPublisher{runtime: &Runtime{st: st, brokers: &memberBrokers{byID: byID}}}
	ready := memberBrokerStatus{Ready: true, Reason: memberBrokerReady, ObservedAt: time.Now()}
	if err := st.Create(t.Context(), typed.NewResource[memberBrokerStatus, memberBrokerExtension](
		metadata(memberBrokerType, "node-b"), ready)); err != nil {
		t.Fatal(err)
	}
	var report deploymentstatus.Deployment
	publisher.memberBrokers(t.Context(), &report)
	if got := report.MemberBrokers; len(got) != 2 || got[0].Member != "node-b" ||
		got[0].State != deploymentstatus.Verified || got[1].Member != "node-c" ||
		got[1].State != deploymentstatus.Pending || got[1].Reason != "member_broker_unreported" {
		t.Fatalf("member readback = %+v, want ready B and unreported C", got)
	}
}
