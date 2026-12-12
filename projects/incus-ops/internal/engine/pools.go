package engine

import (
	"context"
	"errors"

	"github.com/sphr2k/incus-ops/internal/incusapi"
)

// checkPools verifies the node's pools through native, the writer of the
// node's member. Pools belong to OpenTofu; incus-ops only verifies them.
func (q *workQueue) checkPools(ctx context.Context, native *incusapi.Writer, n node) error {
	for _, name := range n.pools {
		if native == nil {
			return errDependency
		}
		pool, _, err := native.GetPool(ctx, name)
		if err != nil || !incusapi.PoolManaged(pool, name) {
			return errors.Join(errDependency, incusapi.ErrManagedPool)
		}
	}
	return nil
}
