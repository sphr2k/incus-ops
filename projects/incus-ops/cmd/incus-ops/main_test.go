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
		{"missing command", nil, 2, "Usage: incus-ops <command>"},
		{"help", []string{"--help"}, 0, "Usage: incus-ops <command>"},
		{"version", []string{"--version"}, 0, "dev\n"},
		{"invalid command", []string{"worker"}, 2, "unknown command"},
		{"extra global argument", []string{"--version", "extra"}, 2, "unexpected argument"},
		{"missing plan subcommand", []string{"plan"}, 2, "plan requires a subcommand"},
		{"bootstrap rejects file transport", []string{"bootstrap", "-url", "https://git.example/repo", "-ref", "refs/heads/main", "-broker-control-rpc=false"}, 2, "file-based broker bootstrap has been removed"},
		{"broker is runtime-only", []string{"broker", "run"}, 2, "unknown command"},
		{"init is standalone", []string{"init"}, 2, "unknown command"},
		{"reconcile run is runtime-only", []string{"reconcile", "run"}, 2, "unexpected argument"},
		{"reconcile help", []string{"reconcile", "--help"}, 0, "validate-git  Validate a Git snapshot"},
		{"reconcile version", []string{"reconcile", "--version"}, 0, "dev\n"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			checkRun(t, test.args, test.code, test.want)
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
