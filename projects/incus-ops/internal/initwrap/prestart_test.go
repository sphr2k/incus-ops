//go:build linux || darwin

package initwrap

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sphr2k/incus-ops/internal/policy"
)

func TestRunPreStartGuardsEnvWorkingDirAndTimeout(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "initialized")
	envOut := filepath.Join(dir, "env.txt")
	pwdOut := filepath.Join(dir, "pwd.txt")
	seedFile := filepath.Join(dir, "seed.flag")

	inherited := []string{"PATH=" + os.Getenv("PATH"), "BASE=1"}
	workload := append(append([]string(nil), inherited...), "SECRET_TOKEN=super-secret")

	steps := []PreStartStep{
		{
			Name:            "write-isolated",
			Argv:            []string{"/bin/sh", "-c", "pwd > " + pwdOut + "; env > " + envOut + "; touch " + marker},
			WorkingDir:      dir,
			UnlessExists:    marker,
			TimeoutSeconds:  10,
			Env:             map[string]string{"STEP_ONLY": "yes"},
			PassWorkloadEnv: false,
		},
		{
			Name:            "skip-when-only-if-missing",
			Argv:            []string{"/bin/sh", "-c", "exit 42"},
			OnlyIfExists:    seedFile,
			TimeoutSeconds:  10,
			PassWorkloadEnv: true,
		},
	}

	if err := runPreStart(context.Background(), steps, inherited, workload); err != nil {
		t.Fatalf("runPreStart failed: %v", err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("expected marker file to be created: %v", err)
	}
	pwdBytes, err := os.ReadFile(pwdOut)
	if err != nil || !strings.HasSuffix(strings.TrimSpace(string(pwdBytes)), filepath.Base(dir)) {
		t.Fatalf("unexpected working dir output: %q (%v)", string(pwdBytes), err)
	}
	envBytes, err := os.ReadFile(envOut)
	if err != nil {
		t.Fatal(err)
	}
	envText := string(envBytes)
	if !strings.Contains(envText, "STEP_ONLY=yes") {
		t.Fatalf("expected STEP_ONLY=yes in step env, got: %s", envText)
	}
	if strings.Contains(envText, "SECRET_TOKEN=super-secret") {
		t.Fatalf("passWorkloadEnv=false must isolate step from workload secrets")
	}

	// Second run: marker now exists, so first step must be skipped even with failing command.
	steps[0].Argv = []string{"/bin/sh", "-c", "exit 99"}
	if err := runPreStart(context.Background(), steps, inherited, workload); err != nil {
		t.Fatalf("expected unlessExists to skip step on second run, got: %v", err)
	}

	// OnlyIfExists runs once the file exists, and receives workload env when PassWorkloadEnv=true.
	if err := os.WriteFile(seedFile, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	secretSeen := filepath.Join(dir, "secret.txt")
	if err := runPreStart(context.Background(), []PreStartStep{{
		Name:            "with-workload-env",
		Argv:            []string{"/bin/sh", "-c", `printf %s "$SECRET_TOKEN" > ` + secretSeen},
		OnlyIfExists:    seedFile,
		TimeoutSeconds:  10,
		PassWorkloadEnv: true,
	}}, inherited, workload); err != nil {
		t.Fatalf("expected onlyIfExists step to succeed, got: %v", err)
	}
	gotSecret, err := os.ReadFile(secretSeen)
	if err != nil || string(gotSecret) != "super-secret" {
		t.Fatalf("expected workload env to be passed, got %q (%v)", string(gotSecret), err)
	}

	// Failing step returns ErrPreStart.
	err = runPreStart(context.Background(), []PreStartStep{{
		Name:           "boom",
		Argv:           []string{"/bin/sh", "-c", "exit 7"},
		TimeoutSeconds: 10,
	}}, inherited, workload)
	if !errors.Is(err, ErrPreStart) || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("expected ErrPreStart naming boom, got %v", err)
	}

	// Timeout kills slow process and returns ErrPreStart.
	err = runPreStart(context.Background(), []PreStartStep{{
		Name:           "slow",
		Argv:           []string{"/bin/sleep", "30"},
		TimeoutSeconds: 1,
	}}, inherited, workload)
	if !errors.Is(err, ErrPreStart) || !strings.Contains(err.Error(), "slow") {
		t.Fatalf("expected timeout ErrPreStart naming slow, got %v", err)
	}
}

func TestContractPreStartEncodeDecodeValidation(t *testing.T) {
	c := Contract{
		Version:       policy.Version,
		BindingID:     testBinding,
		MinGeneration: 1,
		Socket:        "/ops-socket/" + policy.SocketFile,
		Argv:          []string{"/usr/local/bin/envoy-gateway", "server"},
		ExpectedEnv:   []string{"APP_TOKEN"},
		PreStart: []PreStartStep{{
			Name:            "certgen",
			Argv:            []string{"/usr/local/bin/envoy-gateway", "certgen", "--local"},
			UnlessExists:    "/var/lib/envoy-gateway/certs/envoy-gateway/tls.crt",
			TimeoutSeconds:  30,
			PassWorkloadEnv: false,
		}},
	}
	raw, err := c.Encode()
	if err != nil {
		t.Fatalf("encode failed: %v", err)
	}
	decoded, err := DecodeContract(raw)
	if err != nil {
		t.Fatalf("decode failed: %v", err)
	}
	if len(decoded.PreStart) != 1 || decoded.PreStart[0].Name != "certgen" {
		t.Fatalf("unexpected decoded preStart: %+v", decoded.PreStart)
	}

	// Reject invalid timeoutSeconds=0.
	c.PreStart[0].TimeoutSeconds = 0
	if _, err := c.Encode(); !errors.Is(err, ErrContract) {
		t.Fatalf("expected ErrContract for invalid timeoutSeconds, got %v", err)
	}

	// Reject cumulative timeoutSeconds exceeding 90s.
	c.PreStart = []PreStartStep{
		{Name: "a", Argv: []string{"/bin/true"}, TimeoutSeconds: 60},
		{Name: "b", Argv: []string{"/bin/true"}, TimeoutSeconds: 31},
	}
	if _, err := c.Encode(); !errors.Is(err, ErrContract) {
		t.Fatalf("expected ErrContract for total timeout > 90s, got %v", err)
	}
}
