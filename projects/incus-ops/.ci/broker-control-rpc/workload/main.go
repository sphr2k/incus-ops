package main

import (
	"errors"
	"os"
	"os/signal"
	"slices"
	"syscall"
)

func main() {
	if len(os.Args) > 1 {
		runManagementFixture()
		return
	}
	if os.Getenv("FIXTURE_SECRET") != "fixture-authorized" {
		os.Exit(1)
	}
	stopped := make(chan os.Signal, 1)
	signal.Notify(stopped, syscall.SIGTERM, syscall.SIGPWR)
	defer signal.Stop(stopped)
	if err := os.WriteFile("/fixture-ready/authorized", []byte("ready"), 0644); err != nil {
		os.Exit(1)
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
