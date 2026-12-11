package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"github.com/sphr2k/charmcli"
	"github.com/sphr2k/charmcli/output"
	"github.com/sphr2k/charmcli/render"
	"github.com/sphr2k/charmcli/ui"

	"github.com/sphr2k/incus-ops/internal/gitsource"
	"github.com/sphr2k/incus-ops/internal/manifest"
)

type validateResult struct {
	Mode               string `json:"mode" yaml:"mode"`
	Valid              bool   `json:"valid" yaml:"valid"`
	ManifestCount      int    `json:"manifestCount,omitempty" yaml:"manifestCount,omitempty"`
	ManagementIdentity string `json:"managementIdentity,omitempty" yaml:"managementIdentity,omitempty"`
	// ManagementChange is unchanged, upgrade, approved or unknown (invalid
	// base) with --management-base.
	ManagementChange string `json:"managementChange,omitempty" yaml:"managementChange,omitempty"`
	Revision         string `json:"revision,omitempty" yaml:"revision,omitempty"`
}

func newValidateCommand(state *cliState) *cobra.Command {
	var (
		project            string
		assetRoot          string
		clusterMembers     []string
		managementIdentity bool
		managementBase     string

		gitURL           string
		gitRef           string
		gitPath          string
		gitTokenFile     string
		gitCAFile        string
		acceptedRevision string
	)
	selector := output.NewSelector(output.Human, output.Human, output.JSON, output.YAML)

	cmd := &cobra.Command{
		Use:   "validate [directory | manifest...]",
		Short: "Validate local or Git resource manifests",
		Example: "  incus-ops validate ./resources\n" +
			"  incus-ops validate --management-identity ./resources\n" +
			"  incus-ops validate --management-base ./base/resources ./resources\n" +
			"  incus-ops validate --git-url https://example.com/repo.git --ref refs/heads/main",
		RunE: func(cmd *cobra.Command, args []string) error {
			format, err := selector.Format()
			if err != nil {
				return charmcli.Usage(err)
			}
			for _, m := range clusterMembers {
				if m == "" {
					return charmcli.Usage(errors.New("--cluster-member cannot be empty"))
				}
			}

			gitMode := gitURL != "" || gitRef != "" || gitTokenFile != "" || gitCAFile != "" || acceptedRevision != "" || cmd.Flags().Changed("path")
			if gitMode {
				if len(args) != 0 {
					return charmcli.Usage(errors.New("git validation mode does not accept positional file arguments"))
				}
				if gitURL == "" || gitRef == "" {
					return charmcli.Usage(errors.New("git validation requires both --git-url and --ref"))
				}
				if managementIdentity || managementBase != "" {
					return charmcli.Usage(errors.New("--management-identity and --management-base are only supported for local manifest validation"))
				}
				if cmd.Flags().Changed("asset-root") {
					return charmcli.Usage(errors.New("--asset-root is only supported for local manifest validation"))
				}
				return runValidateGit(cmd, state, format, gitsource.Config{
					URL:              gitURL,
					Ref:              gitRef,
					Path:             gitPath,
					Project:          project,
					TokenFile:        gitTokenFile,
					CAFile:           gitCAFile,
					AcceptedRevision: acceptedRevision,
					ClusterMembers:   clusterMembers,
				})
			}

			if len(args) == 0 {
				return charmcli.Usage(errors.New("provide a manifest directory, one or more manifest files, or --git-url and --ref"))
			}
			if len(args) > manifest.MaxSourceFiles {
				return charmcli.Usage(fmt.Errorf("too many manifest arguments (max %d)", manifest.MaxSourceFiles))
			}
			return runValidateLocal(cmd, format, args, project, assetRoot, clusterMembers, managementIdentity, managementBase)
		},
	}

	selector.AddFlags(cmd)
	cmd.Flags().StringVar(&project, "project", "", "Default project for manifests that omit metadata.project")
	cmd.Flags().StringVar(&assetRoot, "asset-root", manifest.DefaultAssetRoot, "Admitted repo-relative root for Configuration gitPath assets")
	cmd.Flags().StringArrayVar(&clusterMembers, "cluster-member", nil, "Enrolled cluster member for placement validation (repeatable)")
	cmd.Flags().BoolVar(&managementIdentity, "management-identity", false, "Print the validated management configuration digest")
	cmd.Flags().StringVar(&managementBase, "management-base", "", "Manifest directory of the revision the reconciler runs; reject unapproved management identity changes")

	cmd.Flags().StringVar(&gitURL, "git-url", "", "HTTPS Git repository URL without credentials")
	cmd.Flags().StringVar(&gitRef, "ref", "", "Full branch or tag ref, or SHA-1 commit ID")
	cmd.Flags().StringVar(&gitPath, "path", ".", "Manifest directory relative to the Git repository root")
	cmd.Flags().StringVar(&gitTokenFile, "token-file", "", "Absolute path to a read-only HTTPS Git token file")
	cmd.Flags().StringVar(&gitCAFile, "ca-file", "", "Absolute path to a PEM CA bundle for the Git server")
	cmd.Flags().StringVar(&acceptedRevision, "accepted-revision", "", "Previously accepted SHA-1 commit ID for history verification")

	return cmd
}

func runValidateLocal(cmd *cobra.Command, format output.Format, args []string, project, assetRoot string, members []string, identity bool, base string) error {
	set, err := decodeLocal(args, project, assetRoot, members)
	if err != nil {
		_, _ = fmt.Fprintln(cmd.ErrOrStderr(), err)
		return charmcli.Exit(1)
	}

	res := validateResult{Mode: "local", Valid: true, ManifestCount: set.Count()}
	if base != "" {
		info, err := os.Stat(base)
		if err != nil || !info.IsDir() {
			return charmcli.Usage(errors.New("--management-base requires a manifest directory"))
		}
		previous, err := decodeLocal([]string{base}, project, assetRoot, members)
		if err != nil {
			// The reconciler does not run an invalid revision either, and a
			// failure here would also block the revision that repairs it.
			_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "warning: the base revision does not validate; management changes were not compared:", err)
			res.ManagementChange = "unknown"
		} else if res.ManagementChange, err = compareManagement(cmd.ErrOrStderr(), set, previous); err != nil {
			_, _ = fmt.Fprintln(cmd.ErrOrStderr(), err)
			return charmcli.Exit(1)
		}
	}
	if identity {
		digest, idErr := set.ManagementIdentity()
		if idErr != nil {
			_, _ = fmt.Fprintln(cmd.ErrOrStderr(), idErr)
			return charmcli.Exit(1)
		}
		res.ManagementIdentity = digest
	}
	return writeValidateResult(cmd, format, res)
}

func writeValidateResult(cmd *cobra.Command, format output.Format, res validateResult) error {
	return output.Write(cmd.OutOrStdout(), format, res, output.Renderers[validateResult]{
		Human: func(w io.Writer, v validateResult) error {
			if v.ManagementIdentity != "" {
				_, err := fmt.Fprintln(w, v.ManagementIdentity)
				return err
			}
			styler := render.New(w)
			ui.PrintStatusLine(w, styler, ui.StatusLine{
				Level: ui.EventSuccess,
				Label: fmt.Sprintf("Validated %d manifest(s)", v.ManifestCount),
			})
			return nil
		},
	})
}

// compareManagement classifies the management change from the base revision
// the reconciler runs (#426) and reports notices on stderr.
func compareManagement(stderr io.Writer, set, previous manifest.Set) (string, error) {
	change, err := set.ManagementChangeFrom(previous)
	if err == nil {
		err = change.Err()
	}
	if err != nil {
		return "", err
	}
	if change.StaleApproval(set) {
		_, _ = fmt.Fprintf(stderr, "warning: the %s annotation does not approve this revision; remove it\n", manifest.ApproveManagementChange)
	}
	switch {
	case !change.Changed():
		return "unchanged", nil
	case change.Upgrade:
		return "upgrade", nil
	default:
		_, _ = fmt.Fprintf(stderr, "approved management identity change from %s to %s:\n  %s\n",
			change.From, change.To, strings.Join(change.Fields, "\n  "))
		return "approved", nil
	}
}

// decodeLocal validates a rendered manifest directory or manifest files.
func decodeLocal(args []string, project, assetRoot string, members []string) (manifest.Set, error) {
	var (
		set      manifest.Set
		err      error
		rendered [][]byte
	)
	info, statErr := os.Stat(args[0])
	if len(args) == 1 && statErr == nil && info.IsDir() {
		rendered, err = renderDirectory(args[0])
		if err == nil {
			if len(members) > 0 {
				set, err = manifest.DecodeClusterFiles(project, members, rendered)
			} else {
				set, err = manifest.DecodeFiles(project, rendered)
			}
		}
	} else {
		set, err = decodeLocalFiles(project, args, members)
	}
	if err == nil && len(set.ReferencedGitPaths()) > 0 {
		repoRoot := "."
		if len(args) == 1 && statErr == nil && info.IsDir() {
			repoRoot = args[0]
		}
		var assets map[string]manifest.AssetEntry
		assets, err = manifest.LoadLocalAssets(repoRoot, assetRoot, set.ReferencedGitPaths())
		if err == nil {
			err = set.BindAssets(assetRoot, assets)
		}
	}
	return set, err
}

func runValidateGit(cmd *cobra.Command, state *cliState, format output.Format, cfg gitsource.Config) error {
	ctx, cancel := state.commandContext(cmd.Context(), 0)
	defer cancel()

	source, err := gitsource.New(ctx, cfg)
	if err != nil {
		return charmcli.Failure(err)
	}
	result, pollErr := source.Poll(ctx)
	closeErr := source.Close()
	if err := errors.Join(pollErr, closeErr); err != nil {
		if errors.Is(err, context.Canceled) {
			return err
		}
		_, _ = fmt.Fprintln(cmd.ErrOrStderr(), err)
		return charmcli.Exit(1)
	}

	res := validateResult{Mode: "git", Valid: true, Revision: result.Snapshot.Revision}
	return output.Write(cmd.OutOrStdout(), format, res, output.Renderers[validateResult]{
		Human: func(w io.Writer, v validateResult) error {
			styler := render.New(w)
			ui.PrintStatusLine(w, styler, ui.StatusLine{
				Level: ui.EventSuccess,
				Label: "Validated Git revision",
				Value: v.Revision,
			})
			return nil
		},
	})
}

func newRenderCommand(_ *cliState) *cobra.Command {
	var (
		project        string
		assetRoot      string
		clusterMembers []string
	)
	cmd := &cobra.Command{
		Use:     "render <directory>",
		Short:   "Render local .yaml.gotmpl manifests to normalized KYAML",
		Args:    cobra.ExactArgs(1),
		Example: "  incus-ops render ./resources",
		RunE: func(cmd *cobra.Command, args []string) error {
			for _, m := range clusterMembers {
				if m == "" {
					return charmcli.Usage(errors.New("--cluster-member cannot be empty"))
				}
			}
			rendered, err := renderDirectory(args[0])
			if err != nil {
				_, _ = fmt.Fprintln(cmd.ErrOrStderr(), err)
				return charmcli.Exit(1)
			}
			var set manifest.Set
			if len(clusterMembers) > 0 {
				set, err = manifest.DecodeClusterFiles(project, clusterMembers, rendered)
			} else {
				set, err = manifest.DecodeFiles(project, rendered)
			}
			if err == nil && len(set.ReferencedGitPaths()) > 0 {
				var assets map[string]manifest.AssetEntry
				assets, err = manifest.LoadLocalAssets(args[0], assetRoot, set.ReferencedGitPaths())
				if err == nil {
					err = set.BindAssets(assetRoot, assets)
				}
			}
			if err != nil {
				_, _ = fmt.Fprintln(cmd.ErrOrStderr(), err)
				return charmcli.Exit(1)
			}
			if err := writeRenderPreview(cmd.OutOrStdout(), rendered); err != nil {
				return charmcli.Failure(err)
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&project, "project", "", "Default project for manifests that omit metadata.project")
	cmd.Flags().StringVar(&assetRoot, "asset-root", manifest.DefaultAssetRoot, "Admitted repo-relative root for Configuration gitPath assets")
	cmd.Flags().StringArrayVar(&clusterMembers, "cluster-member", nil, "Enrolled cluster member for placement validation (repeatable)")
	return cmd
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
	if len(members) > 0 {
		return manifest.DecodeCluster(project, members, inputs...)
	}
	return manifest.Decode(project, inputs...)
}
