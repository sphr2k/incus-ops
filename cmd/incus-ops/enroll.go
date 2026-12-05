package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"time"

	"github.com/sphr2k/incus-ops/internal/enrollment"
)

func runEnroll(args []string, stdout, stderr io.Writer) int {
	var cfg enrollment.Options
	flags := flag.NewFlagSet("incus-ops bootstrap enroll", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.StringVar(&cfg.SSHHost, "ssh-host", "", "Kairos SSH host or IP")
	flags.StringVar(&cfg.SSHUser, "ssh-user", "kairos", "Kairos user with authorized non-interactive sudo")
	flags.IntVar(&cfg.SSHPort, "ssh-port", 22, "Kairos SSH port")
	flags.StringVar(&cfg.SSHKey, "ssh-key", "", "Optional absolute SSH identity file")
	flags.StringVar(&cfg.KnownHosts, "known-hosts", "", "Absolute known_hosts file containing the verified Kairos host key")
	flags.StringVar(&cfg.Endpoint, "endpoint", "", "Incus HTTPS origin")
	flags.StringVar(&cfg.Listener, "listen", "", "Private Incus listener IP and port")
	flags.StringVar(&cfg.ClientCert, "client-cert", "", "Public TLS operator certificate file")
	flags.StringVar(&cfg.ClientKey, "client-key", "", "Private TLS operator key used locally for HTTPS verification")
	flags.StringVar(&cfg.ServerPin, "server-cert", "", "Local server certificate pin to create or verify")
	flags.StringVar(&cfg.Name, "name", "incus-ops-operator", "Operator certificate name in Incus")
	apply := flags.Bool("apply", false, "Authorize the initial Incus trust and listener changes")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if flags.NArg() != 0 || !*apply {
		_, _ = fmt.Fprintln(stderr, "enrollment requires explicit -apply")
		return 2
	}
	if err := cfg.Validate(); err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := enrollment.Run(ctx, cfg); err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	_, _ = fmt.Fprintln(stdout, "Verified pinned Incus HTTPS access for the operator")
	return 0
}
