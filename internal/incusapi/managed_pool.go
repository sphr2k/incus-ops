package incusapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"slices"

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

func PoolManaged(pool *api.StoragePool, owner uuid.UUID, name, driver string) bool {
	return pool != nil && pool.Name == name && pool.Driver == driver && pool.Status == api.StoragePoolStatusCreated &&
		pool.Config[poolOwnerKey] == owner.String() && pool.Config[poolBackingKey] == poolBacking(pool)
}

func (c *Client) GetPool(ctx context.Context, name string) (*api.StoragePool, string, error) {
	return c.server.WithContext(ctx).UseProject(api.ProjectDefaultName).GetStoragePool(name)
}

// EnsureManagedPool creates an ordinary dir pool or checks its owner and
// backing source. Adopting existing storage requires an exact approval.
// No existing driver or backing configuration is changed.
func (w *Writer) EnsureManagedPool(ctx context.Context, name, driver string, owner uuid.UUID, approvals []string, guard func() error) (string, error) {
	if driver != "dir" || owner == uuid.Nil || guard == nil {
		return "", ErrManagedPool
	}
	client := w.server.WithContext(ctx).UseProject(api.ProjectDefaultName)
	pool, etag, err := w.GetPool(ctx, name)
	if api.StatusErrorCheck(err, http.StatusNotFound) {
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
	if err != nil || pool == nil || pool.Name != name || pool.Driver != driver || pool.Status != api.StoragePoolStatusCreated ||
		!ExactETag(etag) {
		return "", ErrManagedPool
	}
	if PoolManaged(pool, owner, name, driver) {
		return "", nil
	}

	marker, backing := pool.Config[poolOwnerKey], pool.Config[poolBackingKey]
	if backing != "" || (marker != "" && marker != owner.String()) {
		return "", ErrManagedPool
	}
	if marker == "" {
		digest := poolApproval(pool, owner, etag)
		if !slices.Contains(approvals, digest) {
			return digest, ErrPoolApproval
		}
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
	if err != nil || !PoolManaged(updated, owner, name, driver) {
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
