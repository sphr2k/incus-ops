package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/sphr2k/incus-ops/internal/diskimage"
)

func prepareDisk(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("prepare-disk", flag.ContinueOnError)
	flags.SetOutput(stderr)
	source := flags.String("url", "", "pinned HTTPS disk URL")
	digest := flags.String("sha256", "", "SHA-256 of the downloaded bytes")
	compression := flags.String("compression", "none", "disk compression (none or xz)")
	arch := flags.String("architecture", "", "native Incus architecture")
	origins := flags.String("allowed-origins", "", "comma-separated operator-approved HTTPS origins")
	parent := flags.String("staging", "", "private staging parent directory")
	if err := flags.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	if flags.NArg() != 0 || *parent == "" {
		flags.Usage()
		return 2
	}
	path, err := diskimage.Prepare(context.Background(), *parent, *source, *digest, *compression, *arch, strings.Split(*origins, ","))
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	_, _ = fmt.Fprintln(stdout, path)
	return 0
}
