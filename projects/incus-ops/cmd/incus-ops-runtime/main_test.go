package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestRuntimeDispatch(t *testing.T) {
	tests := []struct {
		args []string
		code int
		want string
	}{
		{[]string{"--help"}, 0, "Usage: incus-ops-runtime"},
		{[]string{"broker", "run"}, 2, "broker requires absolute paths"},
		{[]string{"broker", "run", "-policy-dir", "/ops-policy"}, 2, "flag provided but not defined: -policy-dir"},
		{[]string{"reconcile", "run", "-ack-dir", "/ops-ack"}, 2, "flag provided but not defined: -ack-dir"},
		{[]string{"reconcile", "run", "--plan-adoption", "--apply"}, 2, "adoption requires regular apply to be paused"},
		{[]string{"reconcile", "run", "--plan-journal-recovery", "--apply"}, 2, "journal recovery requires regular apply to be paused"},
		{[]string{"reconcile", "run", "--plan-journal-recovery", "--plan-adoption"}, 2, "journal recovery and adoption are mutually exclusive"},
		{[]string{"reconcile", "recover-cluster", "--apply"}, 2, "flag provided but not defined"},
		{[]string{"reconcile", "recover-cluster"}, 2, "recovery requires the existing journal binding"},
		{[]string{"reconcile", "validate"}, 2, "unexpected argument"},
		{[]string{"reconcile", "run", "-log-level", "verbose"}, 2, "-log-level must be debug, info, warn or error"},
	}
	for _, test := range tests {
		t.Run(strings.Join(test.args, " "), func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if code := run(test.args, &stdout, &stderr); code != test.code {
				t.Fatalf("exit code = %d, want %d", code, test.code)
			}
			output, unused := &stdout, &stderr
			if test.code != 0 {
				output, unused = &stderr, &stdout
			}
			if !strings.Contains(output.String(), test.want) || unused.Len() != 0 {
				t.Fatalf("stdout = %q, stderr = %q, want %q on the expected stream only", &stdout, &stderr, test.want)
			}
		})
	}
}

func TestReconcileRejectsInvalidLogLevelEnvironment(t *testing.T) {
	t.Setenv("INCUS_OPS_LOG_LEVEL", "trace")
	var stdout, stderr bytes.Buffer
	if code := run([]string{"reconcile", "run"}, &stdout, &stderr); code != 2 ||
		!strings.Contains(stderr.String(), "INCUS_OPS_LOG_LEVEL must be debug, info, warn or error") || stdout.Len() != 0 {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, &stdout, &stderr)
	}
}
