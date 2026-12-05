//go:build linux

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/sphr2k/incus-ops/internal/ocipull"
)

func prepareOCI(args []string, stderr io.Writer) int {
	flags := flag.NewFlagSet("prepare-oci", flag.ContinueOnError)
	flags.SetOutput(stderr)
	layout := flags.String("layout", "", "private input OCI layout directory")
	staging := flags.String("staging", "", "private output directory")
	arch := flags.String("architecture", "", "native Incus architecture")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if flags.NArg() != 0 || !filepath.IsAbs(*layout) || !filepath.IsAbs(*staging) || !workerUserNamespace() {
		_, _ = fmt.Fprintln(stderr, "OCI conversion requires an isolated Linux worker and two absolute directories")
		return 2
	}
	if err := ocipull.PrepareSplit(context.Background(), *layout, *staging, *arch); err != nil {
		_, _ = fmt.Fprintln(stderr, "OCI image conversion failed")
		return 1
	}
	return 0
}

func workerUserNamespace() bool {
	if os.Geteuid() != 0 {
		return false
	}
	data, err := os.ReadFile("/proc/self/uid_map")
	if err != nil {
		return false
	}
	first, _, _ := strings.Cut(string(data), "\n")
	fields := strings.Fields(first)
	return len(fields) == 3 && fields[0] == "0" && fields[1] != "0"
}
