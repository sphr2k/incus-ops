package incusapi

import (
	"context"
	"errors"
	"maps"
	"net/http"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"
)

const projectOwnerKey = "user.incus-ops.project-owner"

var ErrManagedProject = errors.New("managed Project unavailable or not owned")

func (w *Writer) ProjectMatches(ctx context.Context, name string, owner uuid.UUID, desired api.ProjectPut) bool {
	if name != w.Project() || owner == uuid.Nil {
		return false
	}
	live, _, err := w.server.WithContext(ctx).GetProject(name)
	return err == nil && projectMatches(live, name, owner, desired)
}

func projectMatches(live *api.Project, name string, owner uuid.UUID, desired api.ProjectPut) bool {
	if live == nil || live.Name != name || live.Config[projectOwnerKey] != owner.String() ||
		live.Description != desired.Description {
		return false
	}
	for key, value := range desired.Config {
		if live.Config[key] != value {
			return false
		}
	}
	return true
}

// EnsureManagedProject uses the existing writer identity and only its
// configured project name. An existing unowned project needs an external
// adoption decision before this controller can manage it.
func (w *Writer) EnsureManagedProject(ctx context.Context, name string, owner uuid.UUID, desired api.ProjectPut, guard func() error) error {
	if name != w.Project() || name == api.ProjectDefaultName || owner == uuid.Nil || guard == nil {
		return ErrManagedProject
	}
	client := w.server.WithContext(ctx)
	live, etag, err := client.GetProject(name)
	if api.StatusErrorCheck(err, http.StatusNotFound) {
		if w.member != "" {
			return ErrClusterMember
		}
		if err := guard(); err != nil {
			return err
		}
		put := desired
		put.Config = maps.Clone(desired.Config)
		put.Config[projectOwnerKey] = owner.String()
		if err := client.CreateProject(api.ProjectsPost{Name: name, ProjectPut: put}); err != nil &&
			!w.ProjectMatches(ctx, name, owner, desired) {
			return ErrManagedProject
		}
	} else {
		if err != nil || live == nil || live.Name != name ||
			live.Config[projectOwnerKey] != owner.String() || !ExactETag(etag) {
			return ErrManagedProject
		}
		if projectMatches(live, name, owner, desired) {
			return nil
		}
		if w.member != "" {
			return ErrClusterMember
		}
		if err := guard(); err != nil {
			return err
		}
		put := live.Writable()
		put.Config = maps.Clone(put.Config)
		maps.Copy(put.Config, desired.Config)
		put.Description = desired.Description
		if err := client.UpdateProject(name, put, etag); err != nil &&
			!w.ProjectMatches(ctx, name, owner, desired) {
			return ErrManagedProject
		}
	}
	if !w.ProjectMatches(ctx, name, owner, desired) {
		return ErrManagedProject
	}
	return nil
}
