package engine

import (
	"context"
	"errors"
	"strings"

	"github.com/cosi-project/runtime/pkg/resource"

	"github.com/sphr2k/incus-ops/internal/incusapi"
)

const poolPrefix = "StoragePool///"

func poolID(name string) resource.ID { return poolPrefix + name }

// reconcilePool verifies a referenced pool. OpenTofu provisions pools;
// incus-ops never writes them.
func (q *workQueue) reconcilePool(ctx context.Context, id resource.ID, active sourceSpec) error {
	name := strings.TrimPrefix(id, poolPrefix)
	desired, exists := active.graph.pools[name]
	if !exists {
		return nil
	}
	if !active.Fresh {
		return errDependency
	}
	if q.native == nil {
		return incusapi.ErrManagedPool
	}
	pool, _, err := q.native.GetPool(ctx, name)
	if err != nil || !incusapi.PoolManaged(pool, name, desired.Spec.Incus.Driver) {
		return incusapi.ErrManagedPool
	}
	return nil
}

// checkPools verifies the node's referenced pools through native, the
// writer of the node's member.
func (q *workQueue) checkPools(ctx context.Context, native *incusapi.Writer, active sourceSpec, n node) error {
	for _, name := range n.pools {
		desired, declared := active.graph.pools[name]
		if !declared {
			continue
		}
		if native == nil {
			return errDependency
		}
		pool, _, err := native.GetPool(ctx, name)
		if err != nil || !incusapi.PoolManaged(pool, name, desired.Spec.Incus.Driver) {
			return errors.Join(errDependency, incusapi.ErrManagedPool)
		}
	}
	return nil
}
