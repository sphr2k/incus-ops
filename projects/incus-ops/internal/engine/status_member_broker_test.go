package engine

import (
	"testing"

	"github.com/sphr2k/incus-ops/internal/deploymentstatus"
)

func TestMemberBrokerConditionIsVerifiedOnlyWhenReadyOnThePinnedRelease(t *testing.T) {
	ready := memberBrokerStatus{Ready: true, Reason: memberBrokerReady, Release: "r"}
	if got := memberBrokerCondition("oci", ready); got.State != deploymentstatus.Verified || got.Member != "oci" {
		t.Fatalf("ready broker: %+v", got)
	}
	for name, status := range map[string]memberBrokerStatus{
		"stopped":  {Reason: memberBrokerUnavailable},
		"held":     {Ready: true, Reason: memberBrokerReleaseHeld, ReleaseHeld: true},
		"unacked":  {Launched: true, Reason: "policy_waiting_for_ack"},
		"no round": {},
	} {
		if got := memberBrokerCondition("oci", status); got.State != deploymentstatus.Pending || got.Reason == "" {
			t.Fatalf("%s broker: %+v", name, got)
		}
	}
}
