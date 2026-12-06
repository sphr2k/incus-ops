package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

func planLifecycle(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("plan lifecycle", flag.ContinueOnError)
	flags.SetOutput(stderr)
	project := flags.String("project", "", "default project for manifests that omit metadata.project")
	flags.Usage = func() {
		_, _ = fmt.Fprintln(stderr, "Usage: incus-ops plan lifecycle [-project name] <previous directory> <proposed directory>")
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if flags.NArg() != 2 {
		flags.Usage()
		return 2
	}
	before, err := renderDirectory(flags.Arg(0))
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "previous revision: %v\n", err)
		return 1
	}
	after, err := renderDirectory(flags.Arg(1))
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "proposed revision: %v\n", err)
		return 1
	}
	plan, err := manifest.PlanLifecycleMigration(*project, before, after)
	if err == nil {
		encoder := json.NewEncoder(stdout)
		encoder.SetIndent("", "  ")
		err = encoder.Encode(plan)
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}
