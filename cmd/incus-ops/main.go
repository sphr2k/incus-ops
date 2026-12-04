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
		fmt.Fprint(stderr, usage)
		return 2
	}

	switch args[0] {
	case "-h", "--help":
		if len(args) == 1 {
			fmt.Fprint(stdout, usage)
			return 0
		}
	case "--version":
		if len(args) == 1 {
			fmt.Fprintln(stdout, version)
			return 0
		}
	case "reconcile", "broker", "init":
		role := args[0]
		if role == "reconcile" && len(args) > 1 && args[1] == "validate" {
			return validateManifests(args[2:], stdout, stderr)
		}
		if len(args) == 1 {
			fmt.Fprintf(stderr, "incus-ops %s: role is not implemented yet\n", role)
			return 1
		}
		if len(args) == 2 {
			switch args[1] {
			case "-h", "--help":
				fmt.Fprintf(stdout, "Usage: incus-ops %s\n", role)
				if role == "reconcile" {
					fmt.Fprintln(stdout, "       incus-ops reconcile validate [-project name] <manifest>...")
				}
				fmt.Fprintln(stdout, "\nRuntime reconciliation and secret handling are still under development.")
				return 0
			case "--version":
				fmt.Fprintln(stdout, version)
				return 0
			}
		}
		fmt.Fprintf(stderr, "incus-ops %s: unexpected argument %q\n", role, args[1])
		return 2
	default:
		fmt.Fprintf(stderr, "incus-ops: unknown role or option %q\n", args[0])
		fmt.Fprint(stderr, usage)
		return 2
	}

	fmt.Fprintf(stderr, "incus-ops: unexpected argument %q\n", args[1])
	return 2
}
