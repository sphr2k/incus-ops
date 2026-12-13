package main

import (
	"strings"
	"testing"
	"time"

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

func TestControlReadbackRequiresEveryMemberBroker(t *testing.T) {
	for _, test := range []struct {
		name      string
		condition deploymentstatus.Condition
		held      bool
		wantCode  int
		want      string
	}{
		{"unreported", deploymentstatus.Condition{State: deploymentstatus.Pending, Reason: "member_broker_unreported"}, false, 1, "member_broker_not_ready"},
		{"earlier release", deploymentstatus.Condition{State: deploymentstatus.Pending, Reason: "member_broker_release_held"}, true, 1, "member_broker_not_ready"},
		{"both acknowledged", deploymentstatus.Condition{State: deploymentstatus.Verified, Reason: "member_broker_ready"}, false, 0, "rollout_converged"},
	} {
		t.Run(test.name, func(t *testing.T) {
			status := convergedStatus(time.Now())
			status.MemberBrokers = []deploymentstatus.MemberBroker{
				{Member: "node-b", PolicyGeneration: 7, Condition: deploymentstatus.Condition{State: deploymentstatus.Verified, Reason: "member_broker_ready"}},
				{Member: "node-c", ReleaseHeld: test.held, Condition: test.condition},
			}
			status.Resources[0].Member = "node-b"
			f := newCLIFixtureWithStatus(t, status)
			remote := []string{"--control-url", f.url, "--server-pin", f.pin, "--client-cert", f.clientCert, "--client-key", f.clientKy}

			statusArgs := append([]string{"status", "--expect-revision", status.ActiveRevision, "--expect-digest", status.Release.PinnedDigest}, remote...)
			code, out, stderr := runCLI(t, statusArgs...)
			if code != test.wantCode || !strings.Contains(out, test.want) ||
				!strings.Contains(out, "Broker node-b") || !strings.Contains(out, "Broker node-c") {
				t.Fatalf("strict status: exit=%d stdout=%q stderr=%q", code, out, stderr)
			}
			describeArgs := append([]string{"describe", "instance", status.Resources[0].Name}, remote...)
			if code, out, stderr := runCLI(t, describeArgs...); code != 0 || !strings.Contains(out, "member node-b") {
				t.Fatalf("member describe: exit=%d stdout=%q stderr=%q", code, out, stderr)
			}
		})
	}
}
