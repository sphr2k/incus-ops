package incusapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"net/http"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"
)

const (
	poolOwnerKey   = "user.incus-ops.pool-owner"
	poolBackingKey = "user.incus-ops.pool-backing"
)

var (
	ErrManagedPool  = errors.New("managed pool unavailable or changed")
	ErrPoolApproval = errors.New("pool adoption needs approval")
)

// PoolManaged reports whether the pool is usable by this controller. An
// existing pool belongs to another writer, so only its shape is verified.
func PoolManaged(pool *api.StoragePool, owner uuid.UUID, name, driver string, existing bool) bool {
	if pool == nil || pool.Name != name || pool.Driver != driver || pool.Status != api.StoragePoolStatusCreated {
		return false
	}
	return existing || pool.Config[poolOwnerKey] == owner.String() && pool.Config[poolBackingKey] == poolBacking(pool)
}

func (c *Client) GetPool(ctx context.Context, name string) (*api.StoragePool, string, error) {
	return c.server.WithContext(ctx).UseProject(api.ProjectDefaultName).GetStoragePool(name)
}

// EnsureManagedPool creates an ordinary dir pool or checks its owner and
// backing source. Adopting existing storage requires an exact approval.
// No existing driver or backing configuration is changed.
func (w *Writer) EnsureManagedPool(ctx context.Context, name, driver string, owner uuid.UUID, existing bool, approvals []string, guard func() error) (string, error) {
	if driver != "dir" || owner == uuid.Nil || guard == nil {
		return "", ErrManagedPool
	}
	client := w.server.WithContext(ctx).UseProject(api.ProjectDefaultName)
	pool, etag, err := w.GetPool(ctx, name)
	if existing {
		if err != nil || !PoolManaged(pool, owner, name, driver, true) {
			return "", ErrManagedPool
		}
		return "", nil
	}
	if api.StatusErrorCheck(err, http.StatusNotFound) {
		if w.member != "" {
			return "", ErrClusterMember
		}
		if err := guard(); err != nil {
			return "", err
		}
		createErr := client.CreateStoragePool(api.StoragePoolsPost{
			Name: name, Driver: driver, StoragePoolPut: api.StoragePoolPut{Config: api.ConfigMap{poolOwnerKey: owner.String()}},
		})
		pool, etag, err = w.GetPool(ctx, name)
		if err != nil || pool == nil || pool.Config[poolOwnerKey] != owner.String() {
			return "", errors.Join(ErrManagedPool, createErr)
		}
	}
	if err != nil {
		return "", ErrManagedPool
	}
	observed := compareBootstrapPool(pool, etag, name, driver, owner, approvals, false)
	switch observed.Action {
	case "unchanged":
		return "", nil
	case "blocked":
		if observed.Approval != "" {
			return observed.Approval, ErrPoolApproval
		}
		return "", ErrManagedPool
	}

	if w.member != "" {
		return "", ErrClusterMember
	}

	if err := guard(); err != nil {
		return "", err
	}
	put := pool.Writable()
	put.Config = maps.Clone(put.Config)
	if put.Config == nil {
		put.Config = make(api.ConfigMap)
	}
	put.Config[poolOwnerKey], put.Config[poolBackingKey] = owner.String(), poolBacking(pool)
	updateErr := client.UpdateStoragePool(name, put, etag)
	updated, _, err := w.GetPool(ctx, name)
	if err != nil || !PoolManaged(updated, owner, name, driver, false) {
		return "", errors.Join(ErrManagedPool, updateErr)
	}
	return "", nil
}

func poolBacking(pool *api.StoragePool) string {
	sum := sha256.Sum256([]byte(pool.Driver + "\x00" + pool.Config["source"]))
	return hex.EncodeToString(sum[:])
}

func poolApproval(pool *api.StoragePool, owner uuid.UUID, etag string) string {
	data, _ := json.Marshal(struct {
		Name, Driver, Description, Owner, ETag string
		Config                                 api.ConfigMap
	}{pool.Name, pool.Driver, pool.Description, owner.String(), etag, pool.Config})
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
