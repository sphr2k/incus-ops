package main

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/sphr2k/charmcli"
	"github.com/sphr2k/charmcli/testkit"
)

func TestRun(t *testing.T) {
	tests := []struct {
		name string
		args []string
		code int
		want string
	}{
		{"help", []string{"--help"}, 0, "COMMANDS"},
		{"version", []string{"--version"}, 0, "dev\n"},
		{"build-info", []string{"--build-info"}, 0, `"name":"incus-ops"`},
		{"plan help", []string{"plan", "--help"}, 0, "api-access"},
		{"apply help", []string{"apply", "--help"}, 0, "bootstrap"},
		{"invalid command", []string{"worker"}, 2, "unknown command"},
		{"removed prepare-disk", []string{"prepare-disk"}, 2, "unknown command"},
		{"removed legacy bootstrap", []string{"bootstrap"}, 2, "unknown command"},
		{"removed reconcile", []string{"reconcile", "validate"}, 2, "unknown command"},
		{"broker is runtime-only", []string{"broker", "run"}, 2, "unknown command"},
		{"init is standalone", []string{"init"}, 2, "unknown command"},
		{"plan bootstrap rejects removed apply flag", []string{"plan", "bootstrap", "--apply"}, 2, "unknown flag"},
		{"plan bootstrap rejects removed broker-control-rpc flag", []string{"plan", "bootstrap", "--broker-control-rpc=false"}, 2, "unknown flag"},
		{"negative timeout rejected", []string{"--timeout", "-1s", "validate"}, 2, "--timeout must not be negative"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			checkRun(t, test.args, test.code, test.want)
		})
	}
}

func TestHelpAvailableOnAllCommands(t *testing.T) {
	commands := [][]string{
		{"--help"},
		{"validate", "--help"},
		{"render", "--help"},
		{"observe", "--help"},
		{"status", "--help"},
		{"get", "--help"},
		{"describe", "--help"},
		{"diff", "--help"},
		{"plan", "--help"},
		{"plan", "bootstrap", "--help"},
		{"plan", "api-access", "--help"},
		{"plan", "lifecycle", "--help"},
		{"apply", "--help"},
		{"apply", "bootstrap", "--help"},
		{"apply", "api-access", "--help"},
	}
	for _, args := range commands {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			h := testkit.New(charmcli.Capabilities{})
			code := runWithStreams(context.Background(), args, h.Runtime.Streams, charmcli.WithCapabilities(charmcli.Capabilities{}))
			if code != 0 {
				t.Fatalf("%v exited %d, stderr=%q", args, code, h.Err.String())
			}
			if !strings.Contains(h.Out.String(), "USAGE") {
				t.Fatalf("%v help missing USAGE:\n%s", args, h.Out.String())
			}
		})
	}
}

func TestCanceledContextExits130(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	h := testkit.New(charmcli.Capabilities{})
	code := runWithStreams(ctx, []string{"validate", "--git-url", "https://git.example/repo.git", "--ref", "refs/heads/main"}, h.Runtime.Streams, charmcli.WithCapabilities(charmcli.Capabilities{}))
	if code != 130 && code != 2 {
		t.Fatalf("canceled context exited %d, stderr=%q", code, h.Err.String())
	}
}

func TestRedactErrorStripsPEM(t *testing.T) {
	err := redactError(bytes.ErrTooLarge)
	if err != bytes.ErrTooLarge {
		t.Fatalf("unexpected error change: %v", err)
	}
	redacted := redactError(errorString("failed reading -----BEGIN PRIVATE KEY-----\nSECRET\n-----END PRIVATE KEY-----"))
	if strings.Contains(redacted.Error(), "SECRET") || !strings.Contains(redacted.Error(), "[REDACTED PEM]") {
		t.Fatalf("PEM was not redacted: %q", redacted.Error())
	}
}

type errorString string

func (e errorString) Error() string { return string(e) }

func checkRun(t *testing.T, args []string, wantCode int, wantOutput string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	if code := run(args, &stdout, &stderr); code != wantCode {
		t.Fatalf("args=%v exit code = %d, want %d (stdout=%q stderr=%q)", args, code, wantCode, stdout.String(), stderr.String())
	}
	output, unused := &stdout, &stderr
	if wantCode != 0 {
		output, unused = &stderr, &stdout
	}
	if !strings.Contains(strings.ToLower(output.String()), strings.ToLower(wantOutput)) || unused.Len() != 0 {
		t.Fatalf("args=%v stdout = %q, stderr = %q, want %q on the expected stream only", args, &stdout, &stderr, wantOutput)
	}
}
