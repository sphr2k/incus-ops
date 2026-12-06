package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestRun(t *testing.T) {
	tests := []struct {
		name string
		args []string
		code int
		want string
	}{
		{"missing role", nil, 2, "Usage: incus-ops <role>"},
		{"help", []string{"--help"}, 0, "Usage: incus-ops <role>"},
		{"version", []string{"--version"}, 0, "dev\n"},
		{"invalid role", []string{"worker"}, 2, "unknown role"},
		{"extra global argument", []string{"--version", "extra"}, 2, "unexpected argument"},
		{"broker rejects file policy", []string{"broker", "run", "-policy-dir", "/ops-policy"}, 2, "flag provided but not defined: -policy-dir"},
		{"reconciler rejects file ACK", []string{"reconcile", "run", "-ack-dir", "/ops-ack"}, 2, "flag provided but not defined: -ack-dir"},
		{"bootstrap rejects file transport", []string{"bootstrap", "-url", "https://git.example/repo", "-ref", "refs/heads/main", "-broker-control-rpc=false"}, 2, "file-based broker bootstrap has been removed"},
		{"adoption cannot run with normal apply", []string{"reconcile", "run", "--plan-adoption", "--apply"}, 2, "adoption requires regular apply to be paused"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			checkRun(t, test.args, test.code, test.want)
		})
	}
}

func TestRoles(t *testing.T) {
	for _, role := range []string{"reconcile", "broker", "init"} {
		t.Run(role, func(t *testing.T) {
			switch role {
			case "broker":
				checkRun(t, []string{role}, 2, "Usage: incus-ops broker run")
				checkRun(t, []string{role, "run"}, 2, "broker requires absolute paths")
			case "init":
				checkRun(t, []string{role}, 2, "Usage: incus-ops init")
			case "reconcile":
				checkRun(t, []string{role}, 2, "Usage: incus-ops reconcile <command>")
				checkRun(t, []string{role, "--help"}, 0, "validate-git  Validate a Git snapshot")
			}
			checkRun(t, []string{role, "--version"}, 0, "dev\n")
			checkRun(t, []string{role, "--help"}, 0, "Usage: incus-ops "+role)
			checkRun(t, []string{role, "--help", "extra"}, 2, "unexpected argument")
		})
	}
}

func checkRun(t *testing.T, args []string, wantCode int, wantOutput string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	if code := run(args, &stdout, &stderr); code != wantCode {
		t.Fatalf("exit code = %d, want %d", code, wantCode)
	}
	output, unused := &stdout, &stderr
	if wantCode != 0 {
		output, unused = &stderr, &stdout
	}
	if !strings.Contains(output.String(), wantOutput) || unused.Len() != 0 {
		t.Fatalf("stdout = %q, stderr = %q, want %q on the expected stream only", &stdout, &stderr, wantOutput)
	}
}
