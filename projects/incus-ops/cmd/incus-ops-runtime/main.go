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

const usage = `Usage: incus-ops-runtime <command>

Commands:
  reconcile run              Reconcile Incus resources from Git
  reconcile recover-cluster  Recover recorded creates without Incus writes
  reconcile migrate-cluster  Rehearse the cluster journal migration on a copy (-dry-run)
  broker run      Resolve and serve authorized workload secrets

Options:
  -h, --help      Show help
  --version       Show the version
  --build-info    Show JSON build identity
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprint(stderr, usage)
		return 2
	}
	if len(args) == 1 {
		if buildinfo.Write(args[0], stdout, "incus-ops-runtime", version, sourceRevision) {
			return 0
		}
		if args[0] == "-h" || args[0] == "--help" {
			_, _ = fmt.Fprint(stdout, usage)
			return 0
		}
	}
	switch args[0] {
	case "prepare-oci":
		return prepareOCI(args[1:], stderr)
	case "prepare-disk":
		return diskimage.Command(args[1:], stdout, stderr)
	case "reconcile", "broker":
		return runRole(args[0], args[1:], stdout, stderr)
	default:
		_, _ = fmt.Fprintf(stderr, "incus-ops-runtime: unexpected argument %q\n", args[0])
		return 2
	}
}

func runRole(role string, args []string, stdout, stderr io.Writer) int {
	if len(args) == 1 {
		if buildinfo.Write(args[0], stdout, "incus-ops-runtime", version, sourceRevision) {
			return 0
		}
		if args[0] == "-h" || args[0] == "--help" {
			_, _ = fmt.Fprintf(stdout, "Usage: incus-ops-runtime %s run [options]\n", role)
			return 0
		}
	}
	if len(args) != 0 {
		switch {
		case role == "reconcile" && args[0] == "recover-cluster":
			return runClusterRecovery(args[1:], stdout, stderr)
		case role == "reconcile" && args[0] == "migrate-cluster":
			return runClusterMigration(args[1:], stdout, stderr)
		case role == "reconcile" && args[0] == "run":
			return runReconcile(args[1:], stdout, stderr)
		case role == "broker" && args[0] == "run":
			return runBroker(args[1:], stdout, stderr)
		case role == "broker" && args[0] == "ready":
			return runBrokerReady(args[1:], stderr)
		}
		_, _ = fmt.Fprintf(stderr, "incus-ops-runtime %s: unexpected argument %q\n", role, args[0])
		return 2
	}
	_, _ = fmt.Fprintf(stderr, "Usage: incus-ops-runtime %s run [options]\n", role)
	return 2
}
