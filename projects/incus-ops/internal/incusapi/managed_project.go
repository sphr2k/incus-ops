package incusapi

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/google/uuid"
	incus "github.com/lxc/incus/v7/client"
	"github.com/lxc/incus/v7/shared/api"
)

const projectOwnerKey = "user.incus-ops.project-owner"

var (
	ErrManagedProject = errors.New("managed Project unavailable or not owned")
	// ErrProjectDrift marks an owned project whose managed fields differ
	// from Git. A ProjectDriftError names those fields.
	ErrProjectDrift = errors.New("managed Project fields differ")
	// ErrProjectUpdateRejected marks a drift correction that Incus refused.
	ErrProjectUpdateRejected = errors.New("managed Project update rejected")
)

// ProjectDriftError reports the managed project fields that differ from Git.
// Fields are "description" or "config.<key>". It matches ErrManagedProject,
// ErrProjectDrift and, if present, the reason the update did not converge.
type ProjectDriftError struct {
	Fields []string
	Cause  error
}

func (e *ProjectDriftError) Error() string {
	message := ErrProjectDrift.Error() + ": " + strings.Join(e.Fields, ", ")
	if e.Cause != nil {
		message += ": " + e.Cause.Error()
	}
	return message
}

func (e *ProjectDriftError) Unwrap() []error {
	if e.Cause == nil {
		return []error{ErrManagedProject, ErrProjectDrift}
	}
	return []error{ErrManagedProject, ErrProjectDrift, e.Cause}
}

// projectServer returns the connection for project requests. Projects are
// cluster-global, so a member-scoped writer reads and updates them without a
// member target.
func (w *Writer) projectServer(ctx context.Context) incus.InstanceServer {
	if w.inventory != nil {
		return w.inventory.WithContext(ctx)
	}
	return w.server.WithContext(ctx)
}

func (w *Writer) ProjectMatches(ctx context.Context, name string, owner uuid.UUID, desired api.ProjectPut) bool {
	return w.CheckProject(ctx, name, owner, desired) == nil
}

// CheckProject verifies the owned project against Git. It returns a
// ProjectDriftError when only managed fields differ and ErrManagedProject when
// the project is unavailable or has another owner.
func (w *Writer) CheckProject(ctx context.Context, name string, owner uuid.UUID, desired api.ProjectPut) error {
	if name != w.Project() || owner == uuid.Nil {
		return ErrManagedProject
	}
	live, _, err := w.projectServer(ctx).GetProject(name)
	if err != nil || !projectOwned(live, name, owner) {
		return ErrManagedProject
	}
	if fields := projectDrift(live, desired); len(fields) > 0 {
		return &ProjectDriftError{Fields: fields}
	}
	return nil
}

func projectOwned(live *api.Project, name string, owner uuid.UUID) bool {
	return live != nil && live.Name == name && live.Config[projectOwnerKey] == owner.String()
}

// projectDrift lists the managed fields where live differs from desired.
// Unmanaged live config keys are not drift.
func projectDrift(live *api.Project, desired api.ProjectPut) []string {
	var fields []string
	if live.Description != desired.Description {
		fields = append(fields, "description")
	}
	for key, value := range desired.Config {
		// Incus removes a key set to "", so absent matches "".
		if live.Config[key] != value {
			fields = append(fields, "config."+key)
		}
	}
	slices.Sort(fields)
	return fields
}

// EnsureManagedProject uses the existing writer identity and only its
// configured project name. An existing unowned project needs an external
// adoption decision before this controller can manage it. Projects are
// cluster-global, so a member-scoped writer creates and corrects its project
// without a member target.
func (w *Writer) EnsureManagedProject(ctx context.Context, name string, owner uuid.UUID, desired api.ProjectPut, guard func() error) error {
	if name != w.Project() || name == api.ProjectDefaultName || owner == uuid.Nil || guard == nil {
		return ErrManagedProject
	}
	client := w.projectServer(ctx)
	live, etag, err := client.GetProject(name)
	if api.StatusErrorCheck(err, http.StatusNotFound) {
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
		if !w.ProjectMatches(ctx, name, owner, desired) {
			return ErrManagedProject
		}
		return nil
	}
	if err != nil || !projectOwned(live, name, owner) || !ExactETag(etag) {
		return ErrManagedProject
	}
	fields := projectDrift(live, desired)
	if len(fields) == 0 {
		return nil
	}
	if err := guard(); err != nil {
		return err
	}
	put := live.Writable()
	put.Config = maps.Clone(put.Config)
	maps.Copy(put.Config, desired.Config)
	put.Description = desired.Description
	if err := client.UpdateProject(name, put, etag); err != nil {
		if checked := w.CheckProject(ctx, name, owner, desired); checked != nil {
			return &ProjectDriftError{Fields: fields, Cause: errors.Join(ErrProjectUpdateRejected, err)}
		}
		return nil
	}
	return w.CheckProject(ctx, name, owner, desired)
}
