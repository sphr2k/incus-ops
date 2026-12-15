package manifest

import (
	"strings"
	"testing"
)

func TestLogLevelIsValidatedAndLeavesTheManagementIdentity(t *testing.T) {
	plain, err := Decode("project", strings.NewReader(withControlAPI("")))
	if err != nil {
		t.Fatal(err)
	}
	debug, err := Decode("project", strings.NewReader(withControlAPI("  logLevel: debug\n")))
	if err != nil {
		t.Fatal(err)
	}
	if debug.IncusOps.Spec.LogLevel != "debug" {
		t.Fatalf("log level: %q", debug.IncusOps.Spec.LogLevel)
	}
	for _, scheme := range []int{ManagementIdentityScheme, PreviousManagementIdentityScheme} {
		before, err := plain.ManagementIdentityOf(scheme)
		if err != nil {
			t.Fatal(err)
		}
		after, err := debug.ManagementIdentityOf(scheme)
		if err != nil {
			t.Fatal(err)
		}
		if before != after {
			t.Fatalf("scheme %d: setting the log level changed the management identity, which would force a handoff", scheme)
		}
	}
	if _, err := Decode("project", strings.NewReader(withControlAPI("  logLevel: verbose\n"))); err == nil {
		t.Fatal("an unknown log level was accepted")
	}
}
