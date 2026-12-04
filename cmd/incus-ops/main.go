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

Options:
  -h, --help  Show help
  --version   Show the build version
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
				_, _ = fmt.Fprintf(stdout, "Usage: incus-ops %s\n", role)
				switch role {
				case "init":
					_, _ = fmt.Fprintln(stdout, "       incus-ops init -contract <path>")
				case "broker":
					_, _ = fmt.Fprintln(stdout, "       incus-ops broker run [options]")
				case "reconcile":
					_, _ = fmt.Fprintln(stdout, "       incus-ops reconcile validate [-project name] <manifest>...")
					_, _ = fmt.Fprintln(stdout, "       incus-ops reconcile validate-git -url https://host/repo -ref refs/heads/main [options]")
					_, _ = fmt.Fprintln(stdout, "       incus-ops reconcile observe -help")
					_, _ = fmt.Fprintln(stdout, "       incus-ops reconcile run -help")
					_, _ = fmt.Fprintln(stdout, "\nRuntime reconciliation and secret handling are still under development.")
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
			_, _ = fmt.Fprintf(stderr, "incus-ops %s: role is not implemented yet\n", role)
			return 1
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
