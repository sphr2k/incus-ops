package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"syscall"
)

func main() {
	if slices.Contains(os.Args[1:], "-management-upgrade-worker") {
		if _, err := os.Stat("/fixture-record-init-rejection"); err == nil {
			os.Exit(recordInvalidCandidateExit())
		}
	}
	unboundOK := slices.Equal(os.Args[1:], []string{"allow-unbound"})
	if len(os.Args) > 1 && !unboundOK {
		runManagementFixture()
		return
	}
	marker := "authorized"
	switch os.Getenv("FIXTURE_SECRET") {
	case "fixture-authorized":
	case "":
		if !unboundOK {
			os.Exit(1)
		}
		marker = "unbound"
	default:
		os.Exit(1)
	}
	stopped := make(chan os.Signal, 1)
	signal.Notify(stopped, syscall.SIGTERM, syscall.SIGPWR)
	defer signal.Stop(stopped)
	if err := os.WriteFile("/fixture-ready/"+marker, []byte("ready"), 0644); err != nil {
		os.Exit(1)
	}
	// Optional persistent volume for non-root write/restart acceptance.
	if info, err := os.Stat("/data"); err == nil && info.IsDir() {
		if err := os.WriteFile("/data/proof", []byte("nonroot-volume\n"), 0644); err != nil {
			os.Exit(1)
		}
	}
	<-stopped
}

// The fixture image has one deliberate startup failure after the upgrade
// worker releases the handoff. The next native start runs the actual runtime.
func runManagementFixture() {
	args := os.Args[1:]
	_, handoffErr := os.Stat("/ops-handoff/management-upgrade.json")
	if args[0] == "reconcile" && handoffErr == nil && !slices.Contains(args, "-management-upgrade-worker") {
		marker, err := os.OpenFile("/ops-handoff/fixture-interrupted", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err == nil {
			if _, err := marker.WriteString("interrupted"); err != nil {
				os.Exit(2)
			}
			if err := marker.Close(); err != nil {
				os.Exit(2)
			}
			os.Exit(1)
		}
		if !errors.Is(err, os.ErrExist) {
			os.Exit(2)
		}
	}
	_ = syscall.Exec("/ko-app/incus-ops-runtime", os.Args, os.Environ())
	os.Exit(126)
}

// Only the deliberately invalid OCI image enables this probe. Execute the
// unmodified runtime and preserve its result on the shared
// handoff volume, even if Incus discards output from a short-lived container.
func recordInvalidCandidateExit() int {
	command := exec.Command("/ko-app/incus-ops-runtime", os.Args[1:]...)
	command.Args[0] = os.Args[0]
	output, err := command.CombinedOutput()
	status := 0
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		status = exit.ExitCode()
	} else if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 126
	}
	receipt, err := os.CreateTemp("/ops-handoff", ".fixture-init-result-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 125
	}
	defer os.Remove(receipt.Name())
	_, writeErr := fmt.Fprintf(receipt, "%d\n%s", status, output)
	closeErr := receipt.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 125
	}
	if err := os.Rename(receipt.Name(), "/ops-handoff/fixture-init-result"); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 125
	}
	_, _ = os.Stderr.Write(output)
	return status
}
