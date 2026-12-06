package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

func TestVersionedBuild(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the build script requires a POSIX shell")
	}
	const version = "v0.0.0-test"
	const revision = "f0123456789abcdef0123456789abcdef01234567"
	t.Setenv("RELEASE_SOURCE_REVISION", revision)
	dir := t.TempDir()
	first := filepath.Join(dir, "incus-ops")
	second := filepath.Join(dir, "incus-ops-repeat")
	for _, binary := range []string{first, second} {
		runProjectCommand(t, "./scripts/build", version, binary)
	}
	firstBytes, err := os.ReadFile(first)
	if err != nil {
		t.Fatal(err)
	}
	secondBytes, err := os.ReadFile(second)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(firstBytes, secondBytes) {
		t.Fatal("versioned builds of the same source differ")
	}
	if output := runProjectCommand(t, first, "--version"); output != version+"\n" {
		t.Fatalf("unexpected version output: %q", output)
	}
	binaries := []string{first}
	for _, name := range []string{"incus-ops", "incus-ops-runtime", "incus-ops-init"} {
		binary := filepath.Join(dir, name)
		if name != "incus-ops" {
			runProjectCommand(t, "./scripts/build", version, binary, name)
			binaries = append(binaries, binary)
		}
		var info struct {
			Name, Version, SourceRevision string
		}
		output := runProjectCommand(t, binary, "--build-info")
		if err := json.Unmarshal([]byte(output), &info); err != nil || info.Name != name || info.Version != version {
			t.Fatalf("unexpected %s build identity: %q, %v", name, output, err)
		}
		if info.SourceRevision != revision {
			t.Fatalf("unexpected %s source revision: %q", name, info.SourceRevision)
		}
	}
	checkDistributionNotices(t, binaries)
}

func runProjectCommand(t *testing.T, name string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), name, args...)
	cmd.Dir = "../.."
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v\n%s", name, err, output)
	}
	return string(output)
}
