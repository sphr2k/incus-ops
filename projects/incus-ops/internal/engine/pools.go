package engine

import (
	"context"
	"errors"
	"strings"

	"github.com/cosi-project/runtime/pkg/resource"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
)

const poolPrefix = "StoragePool///"

func poolID(name string) resource.ID { return poolPrefix + name }

func (q *workQueue) reconcilePool(ctx context.Context, id resource.ID, active sourceSpec) (string, error) {
	name := strings.TrimPrefix(id, poolPrefix)
	desired, exists := active.graph.pools[name]
	if !exists {
		return "", nil
	}
	if active.graph.managementPending() {
		return "", errManagementUnavailable
	}
	if !active.Fresh {
		return "", errDependency
	}
	if !q.apply {
		return "", errPaused
	}
	if err := q.checkProject(ctx, active); err != nil {
		return "", err
	}
	if q.native == nil {
		return "", incusapi.ErrManagedPool
	}
	guard := func() error {
		current, err := readSource(ctx, q.st)
		if err != nil || !current.Fresh || current.Revision != active.Revision || current.graph == nil {
			return journal.ErrStale
		}
		pool, exists := current.graph.pools[name]
		if !exists || pool.Spec != desired.Spec {
			return journal.ErrStale
		}
		return nil
	}
	return q.native.EnsureManagedPool(ctx, name, desired.Spec.Incus.Driver, q.controller, desired.Spec.Existing, q.poolApprovals, guard)
}

// checkPools verifies the node's managed pools through native, the writer of
// the node's member.
func (q *workQueue) checkPools(ctx context.Context, native *incusapi.Writer, active sourceSpec, n node) error {
	for _, name := range n.pools {
		desired, managed := active.graph.pools[name]
		if !managed {
			continue
		}
		if native == nil {
			return errDependency
		}
		pool, _, err := native.GetPool(ctx, name)
		if err != nil || !incusapi.PoolManaged(pool, q.controller, name, desired.Spec.Incus.Driver, desired.Spec.Existing) {
			return errors.Join(errDependency, incusapi.ErrManagedPool)
		}
	}
	return nil
}
