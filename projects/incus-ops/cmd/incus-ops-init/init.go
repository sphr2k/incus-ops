package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/sphr2k/incus-ops/internal/buildinfo"
	"github.com/sphr2k/incus-ops/internal/initwrap"
)

var (
	version        = "dev"
	sourceRevision = ""
)

const usage = "Usage: incus-ops-init -contract <path>"

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	materialize := false
	if len(args) != 0 {
		switch args[0] {
		case "init":
			args = args[1:]
		case "materialize":
			materialize = true
			args = args[1:]
		}
	}
	if len(args) == 1 {
		if buildinfo.Write(args[0], stdout, "incus-ops-init", version, sourceRevision) {
			return 0
		}
		if args[0] == "-h" || args[0] == "--help" {
			_, _ = fmt.Fprintln(stdout, usage)
			return 0
		}
	}

	flags := flag.NewFlagSet("incus-ops-init", flag.ContinueOnError)
	flags.SetOutput(stderr)
	contract := flags.String("contract", "", "absolute path to the read-only launch contract")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, _ = fmt.Fprintln(stderr, "unexpected argument after init help")
		}
		return 2
	}
	if *contract == "" || flags.NArg() != 0 {
		_, _ = fmt.Fprintln(stderr, usage)
		return 2
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	var err error
	if materialize {
		err = initwrap.Materialize(ctx, *contract)
		if err == nil {
			return 0
		}
	} else {
		err = initwrap.Run(ctx, *contract)
	}
	_, _ = fmt.Fprintln(stderr, err)
	switch {
	case errors.Is(err, initwrap.ErrUnavailable):
		return 75
	case errors.Is(err, initwrap.ErrExec):
		return 126
	default:
		return 78
	}
}
