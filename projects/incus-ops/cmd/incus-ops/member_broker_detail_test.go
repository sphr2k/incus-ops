package main

import (
	"strings"
	"testing"

	"github.com/sphr2k/incus-ops/internal/deploymentstatus"
)

func TestHumanStatusNamesEveryMemberBroker(t *testing.T) {
	ready := memberBrokerDetail(deploymentstatus.MemberBroker{Member: "oci", PolicyGeneration: 7,
		Condition: deploymentstatus.Condition{State: deploymentstatus.Verified, Reason: "member_broker_ready"}})
	if ready.Key != "Broker oci" || !strings.Contains(ready.Value, "member_broker_ready") || !strings.Contains(ready.Value, "gen 7") {
		t.Fatalf("ready broker: %+v", ready)
	}
	held := memberBrokerDetail(deploymentstatus.MemberBroker{Member: "oci", ReleaseHeld: true,
		Condition: deploymentstatus.Condition{State: deploymentstatus.Pending, Reason: "member_broker_unavailable"}})
	if !strings.Contains(held.Value, "member_broker_unavailable") || !strings.Contains(held.Value, "earlier release") {
		t.Fatalf("held broker: %+v", held)
	}
}
