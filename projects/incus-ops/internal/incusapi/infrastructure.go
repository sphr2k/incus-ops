package incusapi

import (
	"context"
	"errors"
	"maps"

	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

// Projects, storage pools and networks belong to OpenTofu (ADR-006,
// 2026-12-12 amendment). incus-ops references them and verifies them
// read-only; it never creates, changes, adopts or marks them.
var (
	ErrManagedProject = errors.New("project unavailable or missing a required setting")
	ErrManagedPool    = errors.New("storage pool unavailable or with another driver")
	ErrManagedNetwork = errors.New("network unavailable, of another type or not visible in the project")
)

// ProjectMatches reports whether the writer's project exists and carries
// every setting the deployment requires.
func (w *Writer) ProjectMatches(ctx context.Context, name string, required api.ProjectPut) bool {
	if name != w.Project() {
		return false
	}
	live, _, err := w.server.WithContext(ctx).GetProject(name)
	return err == nil && projectMatches(live, name, required)
}

func projectMatches(live *api.Project, name string, required api.ProjectPut) bool {
	if live == nil || live.Name != name {
		return false
	}
	for key, value := range required.Config {
		if live.Config[key] != value {
			return false
		}
	}
	return true
}

// PoolManaged reports whether the pool is usable: created, named as declared
// and with the declared driver.
func PoolManaged(pool *api.StoragePool, name, driver string) bool {
	return pool != nil && pool.Name == name && pool.Driver == driver && pool.Status == api.StoragePoolStatusCreated
}

func (c *Client) GetPool(ctx context.Context, name string) (*api.StoragePool, string, error) {
	return c.server.WithContext(ctx).UseProject(api.ProjectDefaultName).GetStoragePool(name)
}

func (w *Writer) networkClient(ctx context.Context, declared manifest.Network) (*api.Network, error) {
	project := declared.Spec.Project
	if project != api.ProjectDefaultName && project != w.Project() {
		return nil, ErrManagedNetwork
	}
	live, _, err := w.server.WithContext(ctx).UseProject(project).GetNetwork(declared.Metadata.Name)
	return live, err
}

// networkMatches reports whether the native network is the declared one: a
// created Incus-managed network of the declared name and type.
func networkMatches(live *api.Network, declared manifest.Network) bool {
	return live != nil && live.Managed && live.Status == api.NetworkStatusCreated &&
		live.Name == declared.Metadata.Name && live.Type == declared.Spec.Type
}

// NetworkReady reports whether the declared network exists in its project.
func (w *Writer) NetworkReady(ctx context.Context, declared manifest.Network) bool {
	live, err := w.networkClient(ctx, declared)
	return err == nil && networkMatches(live, declared)
}

// NetworkUsable verifies the declared network and the effective native
// network as seen from the consumer project before any dependent write.
func (w *Writer) NetworkUsable(ctx context.Context, declared manifest.Network) bool {
	origin, err := w.networkClient(ctx, declared)
	if err != nil || !networkMatches(origin, declared) {
		return false
	}
	effective, _, err := w.GetNetwork(ctx, declared.Metadata.Name)
	return err == nil && networkMatches(effective, declared) && maps.Equal(origin.Config, effective.Config)
}
