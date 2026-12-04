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

	"github.com/sphr2k/incus-ops/internal/initwrap"
)

func runInit(args []string, stderr io.Writer) int {
	flags := flag.NewFlagSet("incus-ops init", flag.ContinueOnError)
	flags.SetOutput(stderr)
	contract := flags.String("contract", "", "absolute path to the read-only launch contract")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, _ = fmt.Fprintln(stderr, "unexpected argument after init help")
		}
		return 2
	}
	if *contract == "" || flags.NArg() != 0 {
		_, _ = fmt.Fprintln(stderr, "Usage: incus-ops init -contract <path>")
		return 2
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	err := initwrap.Run(ctx, *contract)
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
