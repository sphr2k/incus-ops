package deploymentstatus

import "testing"

func TestEvaluateReportsAMemberBrokerThatIsNotReady(t *testing.T) {
	d := Deployment{MemberBrokers: []MemberBroker{{Member: "oci", Condition: Condition{State: Pending, Reason: "member_broker_unavailable"}}}}
	if !d.memberBrokersBlock() {
		t.Fatal("a member broker that is not ready does not block convergence")
	}
	d.MemberBrokers[0].Condition = Condition{State: Verified, Reason: "member_broker_ready"}
	if d.memberBrokersBlock() {
		t.Fatal("a ready member broker blocks convergence")
	}
}
