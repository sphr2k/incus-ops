package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

func localManifests(args []string, stdout, stderr io.Writer, preview bool) int {
	command := "validate"
	if preview {
		command = "render"
	}
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(stderr)
	project := flags.String("project", "", "default project for manifests that omit metadata.project")
	assetRoot := flags.String("asset-root", manifest.DefaultAssetRoot, "admitted repo-relative root for Configuration gitPath assets")
	var identity bool
	var members []string
	registerClusterMembers(flags, &members)
	if !preview {
		flags.BoolVar(&identity, "management-identity", false, "Print the validated management configuration digest")
	}
	flags.Usage = func() {
		if preview {
			_, _ = fmt.Fprintln(flags.Output(), "Usage: incus-ops reconcile render [-project name] <directory>")
		} else {
			_, _ = fmt.Fprintln(flags.Output(), "Usage: incus-ops reconcile validate [-project name] [-management-identity] <directory | manifest...>")
		}
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if flags.NArg() == 0 || flags.NArg() > manifest.MaxSourceFiles || (preview && flags.NArg() != 1) {
		flags.Usage()
		return 2
	}

	var set manifest.Set
	var err error
	var rendered [][]byte
	info, statErr := os.Stat(flags.Arg(0))
	if preview || (flags.NArg() == 1 && statErr == nil && info.IsDir()) {
		rendered, err = renderDirectory(flags.Arg(0))
		if err == nil {
			if members != nil {
				set, err = manifest.DecodeClusterFiles(*project, members, rendered)
			} else {
				set, err = manifest.DecodeFiles(*project, rendered)
			}
		}
	} else {
		set, err = decodeLocalFiles(*project, flags.Args(), members)
	}
	if err == nil && len(set.ReferencedGitPaths()) > 0 {
		repoRoot := "."
		if flags.NArg() == 1 && statErr == nil && info.IsDir() {
			repoRoot = flags.Arg(0)
		}
		var assets map[string]manifest.AssetEntry
		assets, err = manifest.LoadLocalAssets(repoRoot, *assetRoot, set.ReferencedGitPaths())
		if err == nil {
			err = set.BindAssets(*assetRoot, assets)
		}
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	if preview {
		if err := writeRenderPreview(stdout, rendered); err != nil {
			_, _ = fmt.Fprintln(stderr, err)
			return 1
		}
		return 0
	}
	if identity {
		digest, err := set.ManagementIdentity()
		if err != nil {
			_, _ = fmt.Fprintln(stderr, err)
			return 1
		}
		_, _ = fmt.Fprintln(stdout, digest)
		return 0
	}
	_, _ = fmt.Fprintf(stdout, "Validated %d manifest(s)\n", set.Count())
	return 0
}

func decodeLocalFiles(project string, names, members []string) (manifest.Set, error) {
	inputs := make([]io.Reader, 0, len(names))
	for index, name := range names {
		info, err := os.Stat(name)
		if err != nil || !info.Mode().IsRegular() {
			return manifest.Set{}, fmt.Errorf("input %d: expected a readable regular file", index+1)
		}
		file, err := os.Open(name)
		if err != nil {
			return manifest.Set{}, fmt.Errorf("input %d: unable to open manifest", index+1)
		}
		defer func() { _ = file.Close() }()
		inputs = append(inputs, file)
	}
	if members != nil {
		return manifest.DecodeCluster(project, members, inputs...)
	}
	return manifest.Decode(project, inputs...)
}

func registerClusterMembers(flags *flag.FlagSet, members *[]string) {
	flags.Func("cluster-member", "Enrolled cluster member for placement validation (repeatable)", func(value string) error {
		if value == "" {
			return errors.New("cluster member cannot be empty")
		}
		*members = append(*members, value)
		return nil
	})
}
