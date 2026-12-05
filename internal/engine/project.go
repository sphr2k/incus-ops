package engine

import (
	"context"
	"errors"
	"reflect"

	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
)

const managedProjectID = "Project///managed"

var errImageImporterUnavailable = errors.New("image import path unavailable")
var errManagementUnavailable = errors.New("management deployment handoff unavailable")

func desiredProject(project *manifest.Project) api.ProjectPut {
	return api.ProjectPut{Description: project.Spec.Incus.Description, Config: project.Spec.Incus.Config}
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

func (q *workQueue) checkProject(ctx context.Context, active sourceSpec) error {
	project := active.graph.project
	if project != nil && (q.native == nil ||
		!q.native.ProjectMatches(ctx, project.Metadata.Name, q.controller, desiredProject(project))) {
		return incusapi.ErrManagedProject
	}
	return nil
}
