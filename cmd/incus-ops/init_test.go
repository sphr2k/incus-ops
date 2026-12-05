//go:build linux || darwin

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/sphr2k/incus-ops/internal/policy"
)

const initTestBinding = "b-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
const initTestProcess = "INCUS_OPS_INIT_TEST_PROCESS"

type initProcessResult struct {
	PID, UID         int
	CWD, Value, Keep string
	UnexpectedToken  string
	Args             []string
}

func TestInitReplacesProcessAndPreservesApplicationState(t *testing.T) {
	dir := t.TempDir()
	path := initFixture(t, http.StatusOK)
	cmd, output := initCommand(t, dir, path, "exit")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	err := cmd.Wait()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 41 {
		t.Fatalf("app exit status was not preserved: %v", err)
	}
	var result initProcessResult
	if err := json.Unmarshal(output.Bytes(), &result); err != nil {
		t.Fatal("app produced no process result")
	}
	resolvedDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	if result.PID != pid || result.UID != os.Geteuid() || result.CWD != resolvedDir ||
		result.Value != "synthetic\nline" || result.Keep != "unchanged" || result.UnexpectedToken != "" ||
		!slices.Equal(result.Args, []string{"fixture-app", "", "two words", "a\"b'c", "\\x", "雪"}) {
		t.Fatal("application process, credentials, arguments or environment changed")
	}
}

func TestInitExecPassesSignalsToTheApplication(t *testing.T) {
	dir := t.TempDir()
	cmd, _ := initCommand(t, dir, initFixture(t, http.StatusOK), "signal")
	cmd.Stdout = nil
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	scanner := bufio.NewScanner(stdout)
	if !scanner.Scan() {
		t.Fatal("application did not start")
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	err = cmd.Wait()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ProcessState.Sys().(syscall.WaitStatus).Signal() != syscall.SIGTERM {
		t.Fatalf("SIGTERM did not reach the application: %v", err)
	}
}

func TestInitDoesNotExecWithoutTheExpectedValue(t *testing.T) {
	cmd, output := initCommand(t, t.TempDir(), initFixture(t, http.StatusServiceUnavailable), "exit")
	err := cmd.Run()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 78 || output.String() != "broker response does not authorize the launch\n" {
		t.Fatal("missing key did not stop the launch with a redacted diagnostic")
	}
}

func TestInitWrapperFixture(t *testing.T) {
	if os.Getenv(initTestProcess) != "1" {
		return
	}
	index := slices.Index(os.Args, "--")
	if index < 0 || index+2 != len(os.Args) {
		t.Fatal("wrapper fixture argument mismatch")
	}
	os.Exit(run([]string{"init", "-contract", os.Args[index+1]}, os.Stdout, os.Stderr))
}

func TestInitApplicationFixture(t *testing.T) {
	if os.Getenv(initTestProcess) != "1" {
		return
	}
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	index := slices.Index(os.Args, "--")
	if index < 0 {
		t.Fatal("application fixture argument mismatch")
	}
	result := initProcessResult{PID: os.Getpid(), UID: os.Geteuid(), CWD: wd,
		Value: os.Getenv("APP_KEY"), Keep: os.Getenv("KEEP"), UnexpectedToken: os.Getenv("DOPPLER_TOKEN"),
		Args: append([]string{os.Args[0]}, os.Args[index+1:]...)}
	if err := json.NewEncoder(os.Stdout).Encode(result); err != nil {
		t.Fatal(err)
	}
	if os.Getenv("APP_MODE") == "signal" {
		time.Sleep(time.Minute)
	}
	os.Exit(41)
}

func initCommand(t *testing.T, dir, path, mode string) (*exec.Cmd, *bytes.Buffer) {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(executable, filepath.Join(dir, "fixture-app")); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, executable, "-test.run=^TestInitWrapperFixture$", "--", path)
	cmd.Dir = dir
	cmd.Env = []string{initTestProcess + "=1", "APP_MODE=" + mode, "PATH=.", "KEEP=unchanged", "APP_KEY=from-image"}
	output := new(bytes.Buffer)
	cmd.Stdout, cmd.Stderr = output, output
	return cmd, output
}

func initFixture(t *testing.T, status int) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "iop.")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, policy.SocketFile)
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		if status != http.StatusOK {
			_, _ = fmt.Fprint(w, `{"code":"SECRET_MISSING"}`)
			return
		}
		_ = json.NewEncoder(w).Encode(policy.Resolution{Version: policy.Version, BindingID: initTestBinding, Generation: 9,
			Env: map[string]string{"APP_KEY": "synthetic\nline"}})
	}))
	_ = server.Listener.Close()
	server.Listener = listener
	server.Start()
	t.Cleanup(server.Close)
	path := filepath.Join(dir, "launch.json")
	raw, err := json.Marshal(map[string]any{
		"version": 1, "bindingId": initTestBinding, "minGeneration": 7, "socket": socket,
		"argv":        []string{"fixture-app", "-test.run=^TestInitApplicationFixture$", "--", "", "two words", "a\"b'c", "\\x", "雪"},
		"expectedEnv": []string{"APP_KEY"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o400); err != nil {
		t.Fatal(err)
	}
	return path
}
