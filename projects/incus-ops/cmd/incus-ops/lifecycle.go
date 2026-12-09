package main

import (
	"fmt"
	"io"

	"github.com/spf13/cobra"
	"github.com/sphr2k/charmcli"
	"github.com/sphr2k/charmcli/output"
	"github.com/sphr2k/charmcli/render"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

func newPlanLifecycleCommand(_ *cliState) *cobra.Command {
	var project string
	selector := output.NewSelector(output.Human, output.Human, output.JSON, output.YAML)

	cmd := &cobra.Command{
		Use:     "lifecycle <previous-dir> <proposed-dir>",
		Short:   "Preview lifecycle defaults for a proposed revision",
		Args:    cobra.ExactArgs(2),
		Example: "  incus-ops plan lifecycle ./prev/resources ./next/resources",
		RunE: func(cmd *cobra.Command, args []string) error {
			format, err := selector.Format()
			if err != nil {
				return charmcli.Usage(err)
			}
			before, err := renderDirectory(args[0])
			if err != nil {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "previous revision: %v\n", err)
				return charmcli.Exit(1)
			}
			after, err := renderDirectory(args[1])
			if err != nil {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "proposed revision: %v\n", err)
				return charmcli.Exit(1)
			}
			plan, err := manifest.PlanLifecycleMigration(project, before, after)
			if err != nil {
				_, _ = fmt.Fprintln(cmd.ErrOrStderr(), err)
				return charmcli.Exit(1)
			}
			return output.Write(cmd.OutOrStdout(), format, plan, output.Renderers[manifest.LifecycleMigration]{
				Human: renderLifecycleMigration,
			})
		},
	}

	selector.AddFlags(cmd)
	cmd.Flags().StringVar(&project, "project", "", "Default project for manifests that omit metadata.project")
	return cmd
}

func renderLifecycleMigration(w io.Writer, plan manifest.LifecycleMigration) error {
	r := render.New(w)
	_, _ = fmt.Fprintln(w, r.Title("Lifecycle migration plan"))
	details := []render.Detail{
		{Key: "Preview only", Value: fmt.Sprintf("%t", plan.PreviewOnly)},
		{Key: "Previous prune", Value: fmt.Sprintf("%t", plan.PreviousPrune)},
		{Key: "Proposed prune", Value: fmt.Sprintf("%t", plan.ProposedPrune)},
	}
	for _, line := range r.DetailLines(details) {
		_, _ = fmt.Fprintln(w, line)
	}
	if len(plan.Instances) == 0 {
		_, _ = fmt.Fprintln(w, r.Muted("No instance lifecycle declarations found."))
		return nil
	}
	_, _ = fmt.Fprintln(w)
	rows := make([][]render.Cell, 0, len(plan.Instances))
	for _, item := range plan.Instances {
		prev := formatLifecycleSummary(item.PreviousVersion, item.Previous)
		next := formatLifecycleSummary(item.ProposedVersion, item.Proposed)
		tone := render.TonePlain
		if prev != next {
			tone = render.ToneWarning
		}
		rows = append(rows, []render.Cell{
			render.Text(item.Project),
			render.Text(item.Name),
			render.Text(prev),
			render.Styled(next, tone),
		})
	}
	return r.Table(w, render.Table{
		Headers: []string{"PROJECT", "INSTANCE", "PREVIOUS", "PROPOSED"},
		Rows:    rows,
	})
}

func formatLifecycleSummary(apiVersion string, lc *manifest.Lifecycle) string {
	if lc == nil {
		return "removed"
	}
	summary := fmt.Sprintf("power=%s root=%s update=%s delete=%s", lc.PowerState, lc.RootLifecycle, lc.UpdatePolicy, lc.DeletionPolicy)
	if apiVersion == "" {
		return summary
	}
	return fmt.Sprintf("%s (%s)", apiVersion, summary)
}
