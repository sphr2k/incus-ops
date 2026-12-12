package incusapi

import (
	"context"
	"errors"

	"github.com/lxc/incus/v7/shared/api"
)

// Projects, storage pools and networks belong to OpenTofu (ADR-006,
// 2026-12-12 amendment). Manifests reference them by native name; incus-ops
// verifies them read-only and never creates, changes, adopts or marks them.
var (
	ErrManagedProject = errors.New("project unavailable")
	ErrManagedPool    = errors.New("storage pool unavailable")
	ErrManagedNetwork = errors.New("network unavailable or not visible in the project")
)

// ProjectExists reports whether the writer's project exists.
func (w *Writer) ProjectExists(ctx context.Context, name string) bool {
	if name != w.Project() {
		return false
	}
	live, _, err := w.server.WithContext(ctx).GetProject(name)
	return err == nil && live != nil && live.Name == name
}

// PoolManaged reports whether the pool is usable: created and of that name.
func PoolManaged(pool *api.StoragePool, name string) bool {
	return pool != nil && pool.Name == name && pool.Status == api.StoragePoolStatusCreated
}

func (c *Client) GetPool(ctx context.Context, name string) (*api.StoragePool, string, error) {
	return c.server.WithContext(ctx).UseProject(api.ProjectDefaultName).GetStoragePool(name)
}

// NetworkUsable reports whether the named network is a created Incus-managed
// network as seen from the writer's project, whether it lives there or is
// inherited from the default project.
func (w *Writer) NetworkUsable(ctx context.Context, name string) bool {
	live, _, err := w.GetNetwork(ctx, name)
	return err == nil && networkUsable(live, name)
}

func networkUsable(live *api.Network, name string) bool {
	return live != nil && live.Managed && live.Status == api.NetworkStatusCreated && live.Name == name
}
