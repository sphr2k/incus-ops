package engine

import (
	"context"
	"errors"

	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/reconcile"
)

const managedProjectID = "Project///managed"

var errManagementUnavailable = errors.New("management deployment handoff unavailable")

func desiredProject(project *manifest.Project) api.ProjectPut {
	return reconcile.PlanProject(*project)
}

// reconcileProject verifies the referenced project. OpenTofu provisions it;
// incus-ops never writes it.
func (q *workQueue) reconcileProject(ctx context.Context, active sourceSpec) error {
	if active.graph.project == nil {
		return nil
	}
	if !active.Fresh {
		return errDependency
	}
	return q.checkProject(ctx, active)
}

func (q *workQueue) checkProject(ctx context.Context, active sourceSpec) error {
	project := active.graph.project
	if project != nil && (q.native == nil ||
		!q.native.ProjectMatches(ctx, project.Metadata.Name, desiredProject(project))) {
		return incusapi.ErrManagedProject
	}
	return nil
}
