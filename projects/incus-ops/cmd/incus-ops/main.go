package main

import (
	"fmt"
	"io"
	"os"

	"github.com/sphr2k/incus-ops/internal/buildinfo"
	"github.com/sphr2k/incus-ops/internal/diskimage"
)

var (
	version        = "dev"
	sourceRevision = ""
)

const usage = `Usage: incus-ops <command>

Commands:
  reconcile          Validate, render or observe Incus resources
  plan bootstrap     Compare a verified snapshot with the live Incus server
  plan lifecycle     Preview lifecycle defaults for a proposed revision
  apply bootstrap    Apply a reviewed bootstrap plan
  bootstrap          Validate or resume bootstrap through the legacy command
  bootstrap enroll   Establish first Incus HTTPS access on Kairos
  prepare-disk       Stage a pinned QCOW2 as a split Incus image

Read-only:
  status             Report or verify deployment convergence
  get                List accepted resources and their sync state
  describe           Show effective desired and observed resource state
  diff               Show managed-field drift

Options:
  -h, --help    Show help
  --version     Show the version
  --build-info  Show JSON build identity
`

const reconcileUsage = `Usage: incus-ops reconcile <command>

Commands:
  observe       Read Incus inventory and events
  validate      Validate local resource manifests
  render        Preview rendered local resource manifests
  validate-git  Validate a Git snapshot
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprint(stderr, usage)
		return 2
	}
	if len(args) == 1 && buildinfo.Write(args[0], stdout, "incus-ops", version, sourceRevision) {
		return 0
	}

	switch args[0] {
	case "-h", "--help":
		if len(args) == 1 {
			_, _ = fmt.Fprint(stdout, usage)
			return 0
		}
	case "--version", "--build-info":
	case "status", "get", "describe", "diff":
		return runStatusCommand(args[0], args[1:], stdout, stderr)
	case "prepare-disk":
		return diskimage.Command(args[1:], stdout, stderr)
	case "plan", "apply":
		if args[0] == "plan" && len(args) > 1 && args[1] == "lifecycle" {
			return planLifecycle(args[2:], stdout, stderr)
		}
		if len(args) > 1 && args[1] == "bootstrap" {
			return runBootstrapOperation(args[0], args[2:], stdout, stderr)
		}
	case "bootstrap":
		if len(args) > 1 && args[1] == "enroll" {
			return runEnroll(args[2:], stdout, stderr)
		}
		return runBootstrap(args[1:], stdout, stderr)
	case "reconcile":
		return reconcileCommand(args[1:], stdout, stderr)
	default:
		_, _ = fmt.Fprintf(stderr, "incus-ops: unknown command or option %q\n", args[0])
		_, _ = fmt.Fprint(stderr, usage)
		return 2
	}

	if len(args) == 1 {
		_, _ = fmt.Fprintf(stderr, "incus-ops: %s requires a subcommand\n", args[0])
		return 2
	}
	_, _ = fmt.Fprintf(stderr, "incus-ops: unexpected argument %q\n", args[1])
	return 2
}

func reconcileCommand(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprint(stderr, reconcileUsage)
		return 2
	}
	switch args[0] {
	case "validate":
		return localManifests(args[1:], stdout, stderr, false)
	case "render":
		return localManifests(args[1:], stdout, stderr, true)
	case "validate-git":
		return validateGit(args[1:], stdout, stderr)
	case "observe":
		return observeIncus(args[1:], stdout, stderr)
	}
	if len(args) == 1 {
		if buildinfo.Write(args[0], stdout, "incus-ops", version, sourceRevision) {
			return 0
		}
		if args[0] == "-h" || args[0] == "--help" {
			_, _ = fmt.Fprint(stdout, reconcileUsage)
			return 0
		}
	}
	_, _ = fmt.Fprintf(stderr, "incus-ops reconcile: unexpected argument %q\n", args[0])
	return 2
}
