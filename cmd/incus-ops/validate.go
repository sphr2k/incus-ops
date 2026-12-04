package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

func validateManifests(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("validate", flag.ContinueOnError)
	flags.SetOutput(stderr)
	project := flags.String("project", "", "default project for manifests that omit metadata.project")
	flags.Usage = func() {
		fmt.Fprintln(flags.Output(), "Usage: incus-ops reconcile validate [-project name] <manifest>...")
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if flags.NArg() == 0 || flags.NArg() > 128 {
		fmt.Fprintln(stderr, "expected between 1 and 128 manifest files")
		flags.Usage()
		return 2
	}

	inputs := make([]io.Reader, 0, flags.NArg())
	for index, name := range flags.Args() {
		info, err := os.Stat(name)
		if err != nil || !info.Mode().IsRegular() {
			fmt.Fprintf(stderr, "input %d: expected a readable regular file\n", index+1)
			return 1
		}
		file, err := os.Open(name)
		if err != nil {
			fmt.Fprintf(stderr, "input %d: unable to open manifest\n", index+1)
			return 1
		}
		defer file.Close()
		inputs = append(inputs, file)
	}

	set, err := manifest.Decode(*project, inputs...)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	fmt.Fprintf(stdout, "Validated %d manifest(s)\n", len(set.Instances)+len(set.StorageVolumes)+len(set.SecretBindings))
	return 0
}
