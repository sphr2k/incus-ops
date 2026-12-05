package main

import (
	"fmt"
	"io"
	"os"
)

var version = "dev"

const usage = `Usage: incus-ops <role>

Roles:
  reconcile  Reconcile Incus resources from Git
  broker     Resolve and serve workload secrets
  init       Inject workload secrets and execute the application

Setup:
  plan bootstrap    Compare a verified snapshot with the live Incus server
  apply bootstrap   Apply a reviewed bootstrap plan
  bootstrap         Validate or resume bootstrap through the legacy command
  bootstrap enroll  Establish first Incus HTTPS access on Kairos
  prepare-disk      Stage a pinned QCOW2 as a split Incus image

Options:
  -h, --help  Show help
  --version   Show the build version
`

const reconcileUsage = `Usage: incus-ops reconcile <command>

Commands:
  run           Reconcile Incus resources from Git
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

	switch args[0] {
	case "-h", "--help":
		if len(args) == 1 {
			_, _ = fmt.Fprint(stdout, usage)
			return 0
		}
	case "--version":
		if len(args) == 1 {
			_, _ = fmt.Fprintln(stdout, version)
			return 0
		}
	case "prepare-oci":
		return prepareOCI(args[1:], stderr)
	case "prepare-disk":
		return prepareDisk(args[1:], stdout, stderr)
	case "plan", "apply":
		if len(args) > 1 && args[1] == "bootstrap" {
			return runBootstrapOperation(args[0], args[2:], stdout, stderr)
		}
	case "bootstrap":
		if len(args) > 1 && args[1] == "enroll" {
			return runEnroll(args[2:], stdout, stderr)
		}
		return runBootstrap(args[1:], stdout, stderr)
	case "reconcile", "broker", "init":
		role := args[0]
		if role == "broker" && len(args) > 1 {
			switch args[1] {
			case "run":
				return runBroker(args[2:], stdout, stderr)
			case "ready":
				return runBrokerReady(args[2:], stderr)
			}
		}
		if role == "reconcile" && len(args) > 1 {
			switch args[1] {
			case "validate":
				return localManifests(args[2:], stdout, stderr, false)
			case "render":
				return localManifests(args[2:], stdout, stderr, true)
			case "validate-git":
				return validateGit(args[2:], stdout, stderr)
			case "run":
				return runReconcile(args[2:], stdout, stderr)
			case "observe":
				return observeIncus(args[2:], stdout, stderr)
			}
		}
		if len(args) == 2 {
			switch args[1] {
			case "-h", "--help":
				switch role {
				case "init":
					_, _ = fmt.Fprintln(stdout, "Usage: incus-ops init -contract <path>")
				case "broker":
					_, _ = fmt.Fprintln(stdout, "Usage: incus-ops broker run [options]")
				case "reconcile":
					_, _ = fmt.Fprint(stdout, reconcileUsage)
				}
				return 0
			case "--version":
				_, _ = fmt.Fprintln(stdout, version)
				return 0
			}
		}
		if role == "init" {
			return runInit(args[1:], stderr)
		}
		if len(args) == 1 {
			if role == "broker" {
				_, _ = fmt.Fprintln(stderr, "Usage: incus-ops broker run [options]")
				return 2
			}
			_, _ = fmt.Fprint(stderr, reconcileUsage)
			return 2
		}
		_, _ = fmt.Fprintf(stderr, "incus-ops %s: unexpected argument %q\n", role, args[1])
		return 2
	default:
		_, _ = fmt.Fprintf(stderr, "incus-ops: unknown role or option %q\n", args[0])
		_, _ = fmt.Fprint(stderr, usage)
		return 2
	}

	_, _ = fmt.Fprintf(stderr, "incus-ops: unexpected argument %q\n", args[1])
	return 2
}
