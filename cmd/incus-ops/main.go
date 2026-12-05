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
  dns sync          Reconcile opt-in Cloudflare DNS records
  bootstrap         Plan or apply the GitOps bootstrap snapshot
  bootstrap enroll  Establish first Incus HTTPS access on Kairos

Options:
  -h, --help  Show help
  --version   Show the build version
`

const reconcileUsage = `Usage: incus-ops reconcile <command>

Commands:
  run           Reconcile Incus resources from Git
  observe       Read Incus inventory and events
  validate      Validate local resource manifests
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
	case "dns":
		if len(args) > 1 && args[1] == "sync" {
			return runDNS(args[2:], stdout, stderr)
		}
		_, _ = fmt.Fprintln(stderr, "Usage: incus-ops dns sync [options]")
		return 2
	case "bootstrap":
		if len(args) > 1 && args[1] == "enroll" {
			return runEnroll(args[2:], stdout, stderr)
		}
		return runBootstrap(args[1:], stdout, stderr)
	case "reconcile", "broker", "init":
		role := args[0]
		if role == "broker" && len(args) > 1 && args[1] == "run" {
			return runBroker(args[2:], stdout, stderr)
		}
		if role == "reconcile" && len(args) > 1 {
			switch args[1] {
			case "validate":
				return validateManifests(args[2:], stdout, stderr)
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
