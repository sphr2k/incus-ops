package engine

import (
	"context"
	"errors"
	"reflect"

	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/reconcile"
)

const managedProjectID = "Project///managed"

var errManagementUnavailable = errors.New("management deployment handoff unavailable")

func desiredProject(project *manifest.Project) api.ProjectPut {
	return reconcile.PlanProject(*project)
}

func (q *workQueue) reconcileProject(ctx context.Context, active sourceSpec) error {
	project := active.graph.project
	if project == nil {
		return nil
	}
	if active.graph.managementPending() {
		return errManagementUnavailable
	}
	if !active.Fresh {
		return errDependency
	}
	if !q.apply {
		return errPaused
	}
	if q.native == nil {
		return incusapi.ErrManagedProject
	}
	guard := func() error {
		current, err := readSource(ctx, q.st)
		if err != nil || !current.Fresh || current.Revision != active.Revision || current.graph == nil ||
			!reflect.DeepEqual(project, current.graph.project) {
			return journal.ErrStale
		}
		return nil
	}
	return q.native.EnsureManagedProject(ctx, project.Metadata.Name, q.controller, desiredProject(project), guard)
}

// checkProject gates native work on the managed project. Drift in managed
// project fields returns an incusapi.ProjectDriftError naming those fields.
func (q *workQueue) checkProject(ctx context.Context, active sourceSpec) error {
	project := active.graph.project
	if project == nil {
		return nil
	}
	if q.native == nil {
		return incusapi.ErrManagedProject
	}
	return q.native.CheckProject(ctx, project.Metadata.Name, q.controller, desiredProject(project))
}
